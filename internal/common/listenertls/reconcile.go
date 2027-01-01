// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package listenertls

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"slices"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/gateway"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// ConditionType is the condition Reconcile reports on. It stays outside the aggregate
// Ready of a resource: a listener that waits for a Gateway still serves its clients.
const ConditionType = "ListenerTLSReady"

// The reasons of ConditionType.
const (
	ReasonNotRequired                 = "NotRequired"
	ReasonCertificatePending          = "CertificatePending"
	ReasonCertificateError            = "CertificateError"
	ReasonListenerRollout             = "ListenerRollout"
	ReasonBackendTLSPolicyNotAccepted = "BackendTLSPolicyNotAccepted"
	ReasonGatewayAPINotInstalled      = gateway.ReasonGatewayAPINotInstalled
	ReasonListenerTLSReady            = "ListenerTLSReady"
)

const (
	// certificateSuffix follows the name of the Service in the name of the
	// Certificate and of its Secret.
	certificateSuffix = "-listener-tls"
	// certificateDuration and certificateRenewBefore are the values of the
	// certificate of a database server.
	certificateDuration    = 2160 * time.Hour
	certificateRenewBefore = 720 * time.Hour

	// policySettleTime is how long a Gateway has to apply a policy before a listener
	// refuses clear text. It hands the changed route to its proxies in that time.
	policySettleTime = 30 * time.Second
	// policyPolling is the pause before the next look at a policy the Gateway does
	// not apply.
	policyPolling = 30 * time.Second

	// certificateRefreshTime is how long the kubelet may take to write a renewed
	// certificate into the volume of a running pod. It does so in its periodic sync, a
	// minute to a minute and a half apart. The rest covers clocks that differ.
	certificateRefreshTime = 3 * time.Minute
)

// Listener is one Deployment behind one Service of the same name.
type Listener struct {
	// Name names the Service and the Deployment.
	Name string
	// Route names the HTTPRoute that exposes the Service, and is Name when empty.
	Route string
	// Gateway is the exposure the resource asks for, or nil.
	Gateway *commonv1.GatewaySpec
	// ReadsPerConnection says that the server loads the certificate for each
	// connection, so a renewed one needs no rollout. The pods serve it once the
	// kubelet has refreshed their volume.
	ReadsPerConnection bool
	// Disabled says that the resource does not run the listener. Its certificate and
	// its policy are deleted.
	Disabled bool
}

func (l Listener) route() string { return cmp.Or(l.Route, l.Name) }

// Params are the inputs of Reconcile.
type Params struct {
	// Spec is spec.tls of the resource, and Status the field status.tls, which
	// Reconcile writes.
	Spec   *commonv1.ListenerTLSSpec
	Status **commonv1.ListenerTLSStatus
	// Conditions is the condition slice of the resource, and Generation its
	// generation.
	Conditions *[]metav1.Condition
	Generation int64
	Listeners  []Listener
	// Labels are the labels of the Certificates and the policies.
	Labels map[string]string
	// TrustBundleSecretRef is spec.trustBundleSecretRef of the resource.
	TrustBundleSecretRef *commonv1.SecretRefSpec
	// CertManagerAvailable and BackendTLSPolicyAvailable report whether the management
	// cluster serves the kinds. They answer for local children alone; a target cluster
	// is asked in every pass.
	CertManagerAvailable      bool
	BackendTLSPolicyAvailable bool
	// APIReader is gateway.BackendTLSParams.APIReader.
	APIReader client.Reader
	// Now returns the time a policy and a certificate are measured against. Nil is
	// time.Now.
	Now func() time.Time
}

// Result is what one pass of Reconcile decided.
type Result struct {
	// Listeners are the renderings in the order of Params.Listeners.
	Listeners []Rendering
	// Stop is the result of the step. It is zero unless a Deployment that does not
	// exist yet waits for its certificate; then no step behind this one may create it.
	Stop ctrl.Result
	// Recheck asks for another pass and lets the pipeline run on. The caller merges it
	// with commonreconcile.ShortestRequeue into what healthcheck.ScheduleReprobe
	// returned: that function drops the next health probe for any result that is not
	// zero.
	Recheck ctrl.Result
}

// listener is the state of one Listener in a pass.
type listener struct {
	Listener
	// deploy is the live Deployment, or nil.
	deploy *appsv1.Deployment
	// secret holds the complete certificate Secret, or nil.
	secret *corev1.Secret
	// certificateReason says why the certificate is not in order, or is empty.
	certificateReason, certificateMessage string
	// policy is the policy as the API server returned it, or nil.
	policy *gatewayv1.BackendTLSPolicy
	// refresh is the time until the pods of a listener that ReadsPerConnection serve the
	// certificate in the Secret, while its policy depends on that.
	refresh time.Duration
}

// mode is what the pod template of the live Deployment says.
func (l *listener) mode() Mode {
	if l.deploy == nil {
		return ModeClearText
	}
	if m := Mode(l.deploy.Spec.Template.Annotations[ModeAnnotation]); m == ModeTLSOrClearText || m == ModeTLS {
		return m
	}
	return ModeClearText
}

func (l *listener) rolledOut() bool { return l.deploy != nil && deployment.RolledOut(l.deploy) }

// certificateHash returns the hash of the certificate in the Secret, and nothing for a
// server that needs no rollout to serve it.
func (l *listener) certificateHash() string {
	if l.ReadsPerConnection {
		return ""
	}
	sum := sha256.Sum256(l.secret.Data[corev1.TLSCertKey])
	return hex.EncodeToString(sum[:])
}

// servesCertificate reports whether no pod serves a certificate from before the one in
// the Secret. It sets l.refresh for a listener where only time tells.
func (l *listener) servesCertificate(now time.Time) bool {
	switch {
	case l.deploy == nil:
		return true
	case l.ReadsPerConnection:
		l.refresh = max(0, certificateRefreshTime-now.Sub(l.certificateIssued(now)))
		return l.refresh == 0
	}
	return l.rolledOut() && l.deploy.Spec.Template.Annotations[CertificateHashAnnotation] == l.certificateHash()
}

// certificateIssued returns when the certificate came into the Secret at the latest:
// NotBefore, or the last write of the Secret for an issuer that dates NotBefore back. It
// returns now for a certificate it cannot read: nothing says then that the pods have it.
func (l *listener) certificateIssued(now time.Time) time.Time {
	block, _ := pem.Decode(l.secret.Data[corev1.TLSCertKey])
	if block == nil {
		return now
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return now
	}
	issued := certificate.NotBefore
	for _, entry := range l.secret.ManagedFields {
		if entry.Time != nil && entry.Time.After(issued) {
			issued = entry.Time.Time
		}
	}
	return issued
}

// certificateUsable reports whether the listener can render a template with TLS. A
// Deployment that serves TLS already goes on with the Secret it mounts, whatever became
// of the Certificate behind it.
func (l *listener) certificateUsable() bool {
	return l.secret != nil && (l.certificateReason == "" || l.mode().servesTLS())
}

type flow struct {
	Params
	c         client.Client
	scheme    *runtime.Scheme
	owner     client.Object
	listeners []*listener
	// servesPolicies reports whether the cluster serves the BackendTLSPolicy kind.
	servesPolicies bool
	// policiesGone reports whether no policy of the resource is left.
	policiesGone bool
}

// Reconcile brings every listener one step closer to what p.Spec asks for and returns
// what the pod templates render. The mode a listener is in comes from its live
// Deployment and never from the status:
//
//	live template  p.Spec             next template
//	none           absent, any value  clear text, both or TLS alone, at once
//	clear text     present            both, at once
//	both           Refuse             TLS alone, once status.tls is set, the Deployment
//	                                  has rolled out and the Gateway applies the policy
//	both           absent             clear text, once status.tls is empty
//	TLS alone      Accept or absent   both, at once
//
// Between two rows a listener keeps its mode, and so does a Deployment whose certificate
// is missing. status.tls is set once every listener has rolled out with TLS, and says
// Refuse once every one of them refuses clear text. It says Accept again after all take
// both protocols and the policies are gone, and it is emptied one pass before a template
// returns to clear text. A set status.tls therefore means that a client may use HTTPS,
// and an empty one that no pod which has rolled out refuses HTTP.
//
// Without p.Spec a rollout to both protocols that is stuck does not hold a status that says
// Accept: an image that cannot serve TLS starts again only with a template in clear text.
//
// An error leaves the conditions as they were.
func Reconcile(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, p Params) (Result, error) {
	f := &flow{Params: p, c: c, scheme: scheme, owner: owner}
	if f.Now == nil {
		f.Now = time.Now
	}
	if err := f.readDeployments(ctx); err != nil {
		return Result{}, err
	}

	if f.Spec == nil && *f.Status == nil && !f.any(func(l *listener) bool { return l.mode().servesTLS() }) {
		if err := f.deleteCertificates(ctx, func(l *listener) bool { return l.deploy == nil || l.rolledOut() }); err != nil {
			return Result{}, err
		}
		// A listener gets its policy before its first Deployment exists, while status.tls
		// is still empty.
		if err := f.reconcilePolicies(ctx); err != nil {
			return Result{}, err
		}
		f.report(metav1.ConditionTrue, ReasonNotRequired, "spec.tls is not set; the API is served over HTTP")
		return Result{Listeners: make([]Rendering, len(f.listeners))}, nil
	}

	if err := f.deleteCertificates(ctx, func(*listener) bool { return false }); err != nil {
		return Result{}, err
	}
	if err := f.ensureCertificates(ctx); err != nil {
		return Result{}, err
	}
	before := *f.Status
	f.advanceStatus()
	if err := f.reconcilePolicies(ctx); err != nil {
		return Result{}, err
	}
	f.retreatStatus()

	result := Result{Listeners: make([]Rendering, len(f.listeners))}
	for i, l := range f.listeners {
		if l.Disabled {
			continue
		}
		next := f.nextMode(l, before != nil)
		if next.servesTLS() && !l.certificateUsable() {
			if l.deploy == nil {
				result.Stop = ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}
				continue
			}
			result.Listeners[i] = f.keep(l)
			continue
		}
		result.Listeners[i] = f.render(l, next)
	}
	result.Recheck = f.reportProgress()
	for _, l := range f.listeners {
		// The policy drops the former CA in a pass after that time.
		result.Recheck = commonreconcile.ShortestRequeue(result.Recheck, ctrl.Result{RequeueAfter: l.refresh})
	}
	if *f.Status != before {
		result.Recheck = ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}
	}
	return result, nil
}

// any reports whether match holds for a listener the resource runs.
func (f *flow) any(match func(*listener) bool) bool {
	return slices.ContainsFunc(f.listeners, func(l *listener) bool { return !l.Disabled && match(l) })
}

// readDeployments fills f.listeners with the live Deployments.
func (f *flow) readDeployments(ctx context.Context) error {
	for _, spec := range f.Listeners {
		l := &listener{Listener: spec}
		f.listeners = append(f.listeners, l)
		if l.Disabled {
			continue
		}
		key := client.ObjectKey{Namespace: f.owner.GetNamespace(), Name: l.Name}
		deploy := &appsv1.Deployment{}
		if err := f.c.Get(ctx, key, deploy); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("getting Deployment %s: %w", key, err)
		}
		l.deploy = deploy
	}
	return nil
}

// ensureCertificates requests the certificate of every listener and reads its Secret.
// Without spec.tls it only reads, for the pods that still mount one.
func (f *flow) ensureCertificates(ctx context.Context) error {
	available := true
	if f.Spec != nil {
		var err error
		if available, err = f.servesCertificates(); err != nil {
			return err
		}
	}
	for _, l := range f.listeners {
		if l.Disabled {
			continue
		}
		key := client.ObjectKey{Namespace: f.owner.GetNamespace(), Name: CertificateSecretName(l.Name)}
		if f.Spec != nil {
			if !available {
				l.certificateReason = ReasonCertificateError
				l.certificateMessage = "spec.tls needs cert-manager, and " + f.notServed("cert-manager.io/v1 Certificate")
			} else if err := f.ensureCertificate(ctx, l, key); err != nil {
				return err
			}
		}
		if err := f.readCertificateSecret(ctx, l, key); err != nil {
			return err
		}
	}
	return nil
}

func (f *flow) servesCertificates() (bool, error) {
	serves, err := multicluster.ChildrenServeKind(f.c, f.CertManagerAvailable, database.CertificateGVK)
	if err != nil {
		return false, fmt.Errorf("probing the target cluster for the Certificate kind: %w", err)
	}
	return serves, nil
}

// ensureCertificate requests the certificate of l. A Certificate of the name somebody
// else controls is reported and left alone.
func (f *flow) ensureCertificate(ctx context.Context, l *listener, key client.ObjectKey) error {
	existing := &certmanagerv1.Certificate{}
	switch err := f.c.Get(ctx, key, existing); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("getting Certificate %s: %w", key, err)
	default:
		owned, err := multicluster.Controls(f.scheme, f.owner, existing)
		if err != nil {
			return fmt.Errorf("checking the owner of Certificate %s: %w", key, err)
		}
		// A local Certificate nobody controls is claimed, as every local child is.
		if !owned && (multicluster.IsRemote(f.c) || metav1.GetControllerOf(existing) != nil) {
			l.certificateReason = ReasonCertificateError
			l.certificateMessage = fmt.Sprintf("Certificate %s belongs to another resource; delete or rename it", key)
			return nil
		}
	}

	issued, err := commontls.EnsureCertificate(ctx, f.c, f.scheme, f.owner, f.certificate(l, key))
	if err != nil {
		return fmt.Errorf("ensuring the listener certificate: %w", err)
	}
	if !issued {
		l.certificateReason = ReasonCertificatePending
		l.certificateMessage = fmt.Sprintf("Waiting for cert-manager to issue Certificate %s", key)
	}
	return nil
}

// ServiceHosts returns the names a client inside the cluster calls a Service by, which are
// the names in the certificate of its listener.
func ServiceHosts(service, namespace string) []string {
	return []string{
		service,
		service + "." + namespace,
		service + "." + namespace + ".svc",
		service + "." + namespace + ".svc.cluster.local",
	}
}

// certificate renders the certificate of l. The API server limits the common name, the
// name of the Service, to 63 characters.
func (f *flow) certificate(l *listener, key client.ObjectKey) *certmanagerv1.Certificate {
	return &certmanagerv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: f.Labels},
		Spec: certmanagerv1.CertificateSpec{
			SecretName:  key.Name,
			CommonName:  l.Name,
			DNSNames:    ServiceHosts(l.Name, key.Namespace),
			Duration:    &metav1.Duration{Duration: certificateDuration},
			RenewBefore: &metav1.Duration{Duration: certificateRenewBefore},
			PrivateKey:  &certmanagerv1.CertificatePrivateKey{Algorithm: certmanagerv1.ECDSAKeyAlgorithm, Size: 256},
			Usages:      []certmanagerv1.KeyUsage{certmanagerv1.UsageServerAuth, certmanagerv1.UsageDigitalSignature},
			IssuerRef: cmmeta.IssuerReference{
				Name:  f.Spec.IssuerRef.Name,
				Kind:  cmp.Or(f.Spec.IssuerRef.Kind, commonv1.ClusterIssuerKind),
				Group: database.CertificateGVK.Group,
			},
		},
	}
}

// readCertificateSecret keeps the Secret key of l when it holds the pair.
func (f *flow) readCertificateSecret(ctx context.Context, l *listener, key client.ObjectKey) error {
	secret := &corev1.Secret{}
	pending := ""
	switch err := f.c.Get(ctx, key, secret); {
	case apierrors.IsNotFound(err):
		pending = fmt.Sprintf("Waiting for Secret %s", key)
	case err != nil:
		return fmt.Errorf("getting Secret %s: %w", key, err)
	default:
		for _, name := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey} {
			if len(secret.Data[name]) == 0 {
				pending = fmt.Sprintf("Waiting for key %q in Secret %s", name, key)
				break
			}
		}
	}
	if pending == "" {
		l.secret = secret
	} else if l.certificateReason == "" {
		l.certificateReason, l.certificateMessage = ReasonCertificatePending, pending
	}
	return nil
}

// deleteCertificates deletes the certificates of the listeners the resource does not
// run, and of those also names.
func (f *flow) deleteCertificates(ctx context.Context, also func(*listener) bool) error {
	for _, l := range f.listeners {
		if !l.Disabled && !also(l) {
			continue
		}
		serves, err := f.servesCertificates()
		if err != nil {
			return err
		}
		if !serves {
			return nil
		}
		key := client.ObjectKey{Namespace: f.owner.GetNamespace(), Name: CertificateSecretName(l.Name)}
		if _, err := commontls.DeleteCertificate(ctx, f.c, f.scheme, f.owner, key, "listener Certificate"); err != nil {
			return err
		}
	}
	return nil
}

// advanceStatus sets status.tls once every listener has rolled out with TLS, and moves
// it to Refuse once every one of them refuses clear text. A template in clear text
// empties it: an operator from before spec.tls wrote it.
func (f *flow) advanceStatus() {
	if f.any(func(l *listener) bool { return l.deploy != nil && !l.mode().servesTLS() }) {
		*f.Status = nil
		return
	}
	switch {
	case f.any(func(l *listener) bool { return !l.rolledOut() }):
	case !f.any(func(l *listener) bool { return l.mode() != ModeTLS }):
		f.setStatus(commonv1.ListenerClearTextRefuse)
	case *f.Status == nil && f.Spec != nil:
		f.setStatus(commonv1.ListenerClearTextAccept)
	}
}

// setStatus writes status.tls, and leaves the value alone when it says so already.
func (f *flow) setStatus(clearText commonv1.ListenerClearTextPolicy) {
	if *f.Status == nil || (*f.Status).ClearText != clearText {
		*f.Status = &commonv1.ListenerTLSStatus{ClearText: clearText}
	}
}

// abandoned reports whether the rollout of l to both protocols is stuck and spec.tls is gone,
// so the way back to clear text does not wait for it. A status that says Refuse waits,
// because the pods of the last rollout refuse clear text.
func (f *flow) abandoned(l *listener) bool {
	return f.Spec == nil && *f.Status != nil && (*f.Status).ClearText == commonv1.ListenerClearTextAccept &&
		l.mode() == ModeTLSOrClearText && deployment.RolloutStalled(l.deploy) != nil
}

// retreatStatus says Accept again, and without spec.tls empties the status, once every
// listener takes both protocols and no Gateway is told to use TLS any more.
func (f *flow) retreatStatus() {
	if *f.Status == nil || !f.policiesGone ||
		f.any(func(l *listener) bool {
			return l.mode() != ModeTLSOrClearText || (!l.rolledOut() && !f.abandoned(l))
		}) {
		return
	}
	if f.Spec == nil {
		*f.Status = nil
		return
	}
	f.setStatus(commonv1.ListenerClearTextAccept)
}

// refuses reports whether the resource asks for HTTPS alone.
func (f *flow) refuses() bool { return f.Spec != nil && !f.Spec.AcceptsClearText() }

// reconcilePolicies makes the Gateways verify the listeners that are to refuse clear
// text, and deletes the policies once every listener takes it. In between it leaves them
// alone, because some pods still refuse clear text.
func (f *flow) reconcilePolicies(ctx context.Context) error {
	serves, err := multicluster.ChildrenServeKind(f.c, f.BackendTLSPolicyAvailable, gateway.BackendTLSPolicyGVK)
	if err != nil {
		return fmt.Errorf("probing the target cluster for the BackendTLSPolicy kind: %w", err)
	}
	f.servesPolicies = serves
	if !serves {
		f.policiesGone = true
		return nil
	}

	params := gateway.BackendTLSParams{Labels: f.Labels, APIReader: f.APIReader}
	wanted := false
	for _, l := range f.listeners {
		route := gateway.BackendTLSRoute{Name: l.route(), Service: l.Name}
		if f.refuses() && f.gatewayUsesTLS(l) {
			if l.secret == nil && f.TrustBundleSecretRef == nil {
				// The CA is not known. The policy stays as it is.
				return nil
			}
			wanted = true
			route.Gateway = l.Gateway
			if l.secret != nil {
				route.CertificateCA = l.secret.Data[cmmeta.TLSCAKey]
				// A trust bundle holds both CAs itself.
				route.RollingOut = f.TrustBundleSecretRef == nil && !l.servesCertificate(f.Now())
			}
		}
		params.Routes = append(params.Routes, route)
	}
	if !f.refuses() && *f.Status != nil &&
		f.any(func(l *listener) bool {
			return l.mode() == ModeTLS || (l.deploy != nil && !l.rolledOut() && !f.abandoned(l))
		}) {
		return nil
	}
	if wanted {
		if _, params.TrustBundle, err = commontls.ResolveTrustBundle(ctx, f.c, f.owner.GetNamespace(), f.TrustBundleSecretRef); err != nil {
			return fmt.Errorf("reading the CA for the Gateway: %w", err)
		}
	}
	policies, err := gateway.EnsureBackendTLSPolicies(ctx, f.c, f.scheme, f.owner, params)
	if err != nil {
		return err
	}
	for i, l := range f.listeners {
		l.policy = policies[i]
	}
	f.policiesGone = !wanted
	return nil
}

// gatewayUsesTLS reports whether the Gateway of l can speak TLS to every pod: the
// listener serves it, or its Deployment is about to be created with it.
func (f *flow) gatewayUsesTLS(l *listener) bool {
	return !l.Disabled && l.Gateway != nil &&
		(l.deploy == nil || l.mode() == ModeTLS || *f.Status != nil)
}

// nextMode is the table of Reconcile. statusWasSet says whether status.tls was set when
// the pass started, so a client had the chance to read it.
func (f *flow) nextMode(l *listener, statusWasSet bool) Mode {
	live := l.mode()
	switch {
	case f.Spec == nil && live == ModeTLS:
		return ModeTLSOrClearText
	case f.Spec == nil && live == ModeTLSOrClearText && statusWasSet:
		return ModeTLSOrClearText
	case f.Spec == nil:
		return ModeClearText
	case !f.refuses():
		return ModeTLSOrClearText
	case l.deploy == nil || live == ModeTLS:
		return ModeTLS
	case live == ModeTLSOrClearText && statusWasSet && *f.Status != nil && l.rolledOut():
		if problem, _ := f.routeProblem(l); problem == nil {
			return ModeTLS
		}
	}
	return ModeTLSOrClearText
}

// problem is what a condition reports as its reason and message.
type problem struct{ reason, message string }

// routeProblem returns why the Gateway of l does not reach a listener that refuses clear
// text, with the time until the next look, and nil once it does. The settle time counts
// for a listener that still takes clear text; one that refuses it has nothing to wait for.
func (f *flow) routeProblem(l *listener) (*problem, time.Duration) {
	const hint = "; set spec.tls.clearText: Accept for a Gateway that cannot reach a backend over TLS"
	if l.Gateway == nil {
		return nil, 0
	}
	parent := gateway.ParentGateway(l.Gateway, f.owner.GetNamespace())
	switch {
	case !f.servesPolicies:
		return &problem{ReasonGatewayAPINotInstalled, fmt.Sprintf("Gateway %s cannot reach Service %s/%s over TLS: %s",
			parent, f.owner.GetNamespace(), l.Name, f.notServed("gateway.networking.k8s.io/v1 BackendTLSPolicy")) + hint}, 0
	case l.policy == nil:
		return &problem{ReasonListenerRollout, fmt.Sprintf("the BackendTLSPolicy of route %s follows the rollout", l.route())}, 0
	}
	since, unmet := gateway.BackendTLSPolicyAccepted(l.policy, l.Gateway)
	if unmet != "" {
		return &problem{ReasonBackendTLSPolicyNotAccepted, unmet + hint}, policyPolling
	}
	if wait := policySettleTime - f.Now().Sub(since.Time); l.mode() == ModeTLSOrClearText && wait > 0 {
		return &problem{ReasonBackendTLSPolicyNotAccepted, fmt.Sprintf("Gateway %s applies BackendTLSPolicy %s/%s since %s with reason %s, "+
			"and gets %s to hand it to its proxies", parent, l.policy.Namespace, l.policy.Name,
			since.UTC().Format(time.RFC3339), gatewayv1.PolicyReasonAccepted, policySettleTime) + hint}, wait
	}
	return nil, 0
}

// notServed says that the cluster of the children lacks kind and what helps. The
// operator probes its own cluster once at start and a target cluster in every pass.
func (f *flow) notServed(kind string) string {
	if multicluster.IsRemote(f.c) {
		return "the target cluster does not serve the kind " + kind + "; install it there"
	}
	return "the cluster does not serve the kind " + kind + "; install it and restart the operator"
}

// render returns the rendering of l in mode.
func (f *flow) render(l *listener, mode Mode) Rendering {
	if !mode.servesTLS() {
		return Rendering{}
	}
	return Rendering{Mode: mode, secretName: CertificateSecretName(l.Name), certificateHash: l.certificateHash()}
}

// keep returns the rendering the live Deployment of l has, so a missing certificate
// rolls no pod.
func (f *flow) keep(l *listener) Rendering {
	if !l.mode().servesTLS() {
		return Rendering{}
	}
	return Rendering{
		Mode:            l.mode(),
		secretName:      CertificateSecretName(l.Name),
		certificateHash: l.deploy.Spec.Template.Annotations[CertificateHashAnnotation],
	}
}

// reportProgress sets the condition and returns when to look again.
func (f *flow) reportProgress() ctrl.Result {
	for _, l := range f.listeners {
		if !l.Disabled && l.certificateReason != "" {
			f.report(metav1.ConditionFalse, l.certificateReason, l.certificateMessage)
			return ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}
		}
	}
	if f.refuses() {
		for _, l := range f.listeners {
			if l.Disabled {
				continue
			}
			if p, after := f.routeProblem(l); p != nil && p.reason != ReasonListenerRollout {
				f.report(metav1.ConditionFalse, p.reason, p.message)
				return ctrl.Result{RequeueAfter: after}
			}
		}
	}

	target := ModeTLSOrClearText
	switch {
	case f.Spec == nil:
		target = ModeClearText
	case f.refuses():
		target = ModeTLS
	}
	if pending := f.rolloutPending(target); pending != "" {
		f.report(metav1.ConditionFalse, ReasonListenerRollout, pending)
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueDeploymentPolling}
	}
	message := "every listener serves HTTPS and refuses clear text"
	if target == ModeTLSOrClearText {
		message = "every listener serves HTTPS and accepts clear text"
	}
	f.report(metav1.ConditionTrue, ReasonListenerTLSReady, message)
	return ctrl.Result{}
}

// rolloutPending says what keeps status.tls behind target: a listener that is not in it,
// or that has not rolled out with it yet. Later rollouts of the same mode do not count.
func (f *flow) rolloutPending(target Mode) string {
	reached := *f.Status != nil && (*f.Status).ClearText == clearTextOf(target)
	names := map[Mode]string{
		ModeClearText: "HTTP", ModeTLSOrClearText: "HTTP and HTTPS", ModeTLS: "HTTPS alone",
	}
	for _, l := range f.listeners {
		key := client.ObjectKey{Namespace: f.owner.GetNamespace(), Name: l.Name}
		switch {
		case l.Disabled:
		case l.deploy == nil:
			return fmt.Sprintf("Deployment %s does not exist yet", key)
		case !l.rolledOut() && (l.mode() != target || !reached):
			if stalled := deployment.RolloutStalled(l.deploy); stalled != nil {
				return fmt.Sprintf("the rollout of Deployment %s to %s is stuck: %s: %s",
					key, names[l.mode()], stalled.Reason, stalled.Message)
			}
			return fmt.Sprintf("Deployment %s rolls out to serve %s", key, names[l.mode()])
		case l.mode() != target:
			return fmt.Sprintf("Deployment %s serves %s and moves to %s", key, names[l.mode()], names[target])
		}
	}
	return ""
}

// clearTextOf is what status.tls says once every listener is in mode.
func clearTextOf(mode Mode) commonv1.ListenerClearTextPolicy {
	if mode == ModeTLS {
		return commonv1.ListenerClearTextRefuse
	}
	return commonv1.ListenerClearTextAccept
}

func (f *flow) report(status metav1.ConditionStatus, reason, message string) {
	conditions.SetCondition(f.Conditions, metav1.Condition{
		Type:               ConditionType,
		Status:             status,
		ObservedGeneration: f.Generation,
		Reason:             reason,
		Message:            message,
	})
}
