// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// The reasons of the VNCCertificatesReady condition, beside the ones it shares with
// HypervisorTLSReady.
const (
	conditionReasonCertificatesDelivered = "CertificatesDelivered"
	conditionReasonWaitingForHostAddress = "WaitingForHostAddress"
)

// vncCertificateCopyPrefix and the node name make the name of the Secret the
// kvm-node-agent of that node reads. The agent builds the same name.
const vncCertificateCopyPrefix = "tls-vnc-"

// vncCertificateName names the Certificate of one node and its Secret. It starts with
// the pool, because two pools of a Nova on two clusters can hold nodes of one name.
func vncCertificateName(pool, node string) string {
	return naming.BoundedName(pool+"-vnc-"+node, "", validation.DNS1123SubdomainMaxLength)
}

// nodeProblems collects the nodes that share one reason, and what the first of them
// reported. A condition message has room for no more.
type nodeProblems struct {
	nodes []string
	first string
}

func (p *nodeProblems) add(node, what string) {
	if len(p.nodes) == 0 {
		p.first = what
	}
	p.nodes = append(p.nodes, node)
}

func (p *nodeProblems) String() string {
	return namedNodes(p.nodes) + ": " + p.first
}

// reconcileNovaComputeVNCCertificates gives every node the pool runs nova-compute on a
// VNC server certificate, deletes what no node needs any more, and sets
// VNCCertificatesReady. Without an issuer in the Nova no node needs one.
//
// Each certificate is requested where the issuer is, in the namespace and on the
// cluster of the Nova, and copied into the namespace of the pool, where the agent of
// the node reads it.
//
// The result is always zero, and an error ends up in the condition alone: the steps
// behind this one register, drain and release the hosts, and none of them needs a
// certificate. pass.vncCertificatesPoll brings the pool back while the condition is
// False. Only a deleting pool that holds no node gets the error of a failed delete,
// because its finalizers would otherwise be released over a private key.
func (r *NovaComputeReconciler) reconcileNovaComputeVNCCertificates(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute, pass *novaComputePass,
) (ctrl.Result, error) {
	report := func(status metav1.ConditionStatus, reason, message string) {
		conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
			Type:               conditionTypeVNCCertificatesReady,
			Status:             status,
			ObservedGeneration: cr.Generation,
			Reason:             reason,
			Message:            message,
		})
		if status != metav1.ConditionTrue {
			pass.vncCertificatesPoll = ctrl.Result{RequeueAfter: commonreconcile.RequeueSecretPolling}
		}
	}
	released := !cr.DeletionTimestamp.IsZero() && len(cr.Status.Nodes) == 0
	failed := func(reason string, err error) (ctrl.Result, error) {
		report(metav1.ConditionFalse, reason, err.Error())
		if released {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Error(err, "unable to reconcile the VNC server certificates")
		return ctrl.Result{}, nil
	}

	served, err := commonmulticluster.ChildrenServeKind(pass.novaChildren, r.certManagerAvailable, database.CertificateGVK)
	if err != nil {
		return failed(commonmulticluster.CapabilityProbeFailed,
			fmt.Errorf("probing the cluster of the Nova for the Certificate kind: %w", err))
	}
	// The list goes by the key of the label: a name of this pool can be taken by a
	// Certificate another pool made.
	var certs certmanagerv1.CertificateList
	var pools map[string]bool
	if served {
		if err := pass.novaChildren.List(ctx, &certs, client.InNamespace(pass.nova.Namespace),
			client.HasLabels{novav1alpha1.VNCCertificatePoolLabel}); err != nil {
			return failed(conditionReasonCertificateError, fmt.Errorf("listing the VNC server Certificates: %w", err))
		}
		if pools, err = r.existingPools(ctx, cr); err != nil {
			return failed(conditionReasonCertificateError, err)
		}
	}

	issuer := pass.nova.Spec.HypervisorTLSIssuer()
	var nodes, keep []string
	if issuer != nil {
		nodes, keep = vncCertificateNodes(cr)
	}
	var broken, unaddressed, pending nodeProblems
	if served && len(nodes) > 0 {
		broken, unaddressed, pending = r.deliverVNCCertificates(ctx, children, cr, pass, issuer, nodes, certs.Items, pools)
	}
	deleteErrs := r.deleteUnusedVNCCertificates(ctx, children, cr, pass, served, certs.Items, keep)

	var problems []string
	if issuer != nil && !served {
		problems = append(problems, "spec.consoleProxy.hypervisorTLS of the Nova needs cert-manager, and its cluster does not serve the cert-manager.io/v1 Certificate kind")
	}
	if len(broken.nodes) > 0 {
		problems = append(problems, "Unable to deliver the certificate of "+broken.String())
	}
	if len(deleteErrs) > 0 {
		problems = append(problems, fmt.Sprintf("%d failed deletes, the first one: %v", len(deleteErrs), deleteErrs[0]))
	}
	reason := conditionReasonCertificateError
	if len(problems) == 0 {
		reason = conditionReasonCertificatePending
		if len(unaddressed.nodes) > 0 {
			reason = conditionReasonWaitingForHostAddress
		}
	}
	if len(unaddressed.nodes) > 0 {
		problems = append(problems, "Waiting for the host address of "+unaddressed.String())
	}
	if len(pending.nodes) > 0 {
		problems = append(problems, "Waiting for the certificate of "+pending.String())
	}

	switch {
	case len(problems) > 0:
		report(metav1.ConditionFalse, reason, strings.Join(problems, "; "))
	case issuer == nil:
		report(metav1.ConditionTrue, conditionReasonHypervisorTLSNotRequired,
			"The console proxy of the Nova connects to the hypervisors without TLS, or is disabled")
	default:
		report(metav1.ConditionTrue, conditionReasonCertificatesDelivered,
			fmt.Sprintf("%d nodes have a VNC server certificate", len(nodes)))
	}
	if released {
		return ctrl.Result{}, errors.Join(deleteErrs...)
	}
	return ctrl.Result{}, nil
}

// existingPools returns the names of cr and of every other NovaCompute that is still
// there. A pool that lost its drain finalizer by hand, or whose cluster was abandoned,
// leaves its Certificates behind, and the Nova that owns them stays.
func (r *NovaComputeReconciler) existingPools(ctx context.Context, cr *novav1alpha1.NovaCompute) (map[string]bool, error) {
	// The pools of other Novas count too: their Certificates are in the same namespace.
	var list novav1alpha1.NovaComputeList
	if err := r.List(ctx, &list, client.InNamespace(cr.Namespace)); err != nil {
		return nil, fmt.Errorf("listing the NovaComputes in namespace %s: %w", cr.Namespace, err)
	}
	pools := map[string]bool{cr.Name: true}
	for i := range list.Items {
		pools[list.Items[i].Name] = true
	}
	return pools, nil
}

// vncCertificateNodes returns the nodes that get a certificate, and those that keep
// what they have. A Releasing node keeps it until it leaves the status, and a node in
// Conflict belongs to another pool of the Nova.
func vncCertificateNodes(cr *novav1alpha1.NovaCompute) (deliver, keep []string) {
	for _, entry := range cr.Status.Nodes {
		switch entry.Phase {
		case novav1alpha1.NovaComputeNodePending, novav1alpha1.NovaComputeNodeActive, novav1alpha1.NovaComputeNodeDraining:
			deliver = append(deliver, entry.Name)
			keep = append(keep, entry.Name)
		case novav1alpha1.NovaComputeNodeReleasing:
			keep = append(keep, entry.Name)
		case novav1alpha1.NovaComputeNodeConflict:
		}
	}
	return deliver, keep
}

// deliverVNCCertificates brings every node its certificate and returns the nodes
// without one by reason. A node that fails does not stop the others. certs are the
// Certificates of all pools, and pools names the NovaComputes that exist.
func (r *NovaComputeReconciler) deliverVNCCertificates(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute, pass *novaComputePass, issuer *commonv1.IssuerRefSpec,
	nodes []string, certs []certmanagerv1.Certificate, pools map[string]bool,
) (broken, unaddressed, pending nodeProblems) {
	addresses, listErr := r.hostAddresses(ctx, children, cr)
	claims := newAddressClaims(cr.Name, addresses, certs, pools)
	byName := make(map[string]*certmanagerv1.Certificate, len(certs))
	for i := range certs {
		// A Certificate that outlived its pool holds its addresses, but not its name.
		if pools[certs[i].Labels[novav1alpha1.VNCCertificatePoolLabel]] {
			byName[certs[i].Name] = &certs[i]
		}
	}
	for _, node := range nodes {
		name := vncCertificateName(cr.Name, node)
		fail := func(err error) {
			log.FromContext(ctx).Error(err, "unable to deliver a VNC server certificate", "node", node, "certificate", name)
			broken.add(node, err.Error())
		}

		cert := byName[name]
		switch {
		// The agent builds the name from the name of its node, so it cannot be shortened.
		case len(vncCertificateCopyPrefix+node) > validation.DNS1123SubdomainMaxLength:
			fail(fmt.Errorf("the name of Secret %s%s is longer than %d characters",
				vncCertificateCopyPrefix, node, validation.DNS1123SubdomainMaxLength))
			continue
		// The Nova owns the Certificates of all its pools, so the claim of
		// EnsureCertificate would take this one over.
		case cert != nil && cert.Labels[novav1alpha1.VNCCertificatePoolLabel] != cr.Name:
			fail(fmt.Errorf("the name of Certificate %s/%s is taken by NovaCompute %s",
				cert.Namespace, name, cert.Labels[novav1alpha1.VNCCertificatePoolLabel]))
			continue
		case len(addresses[node]) == 0 && cert == nil && listErr != nil:
			fail(listErr)
			continue
		case len(addresses[node]) == 0 && cert == nil:
			unaddressed.add(node, "no nova-compute pod of this pool reports one")
			continue
		}
		if address, holder := claims.conflict(node, name, addresses[node]); holder != "" {
			fail(fmt.Errorf("its pod reports the host address %s, which belongs to %s", address, holder))
			continue
		}

		waiting, err := r.deliverVNCCertificate(ctx, children, cr, pass, issuer, node, addresses[node])
		if err != nil {
			fail(err)
		} else if waiting != "" {
			pending.add(node, waiting)
		}
	}
	return broken, unaddressed, pending
}

// addressClaims says who claims a host address. The kubelet of a node writes the
// addresses of its pods, so a compromised hypervisor can report the address of another
// one. A certificate for that address would let it stand in for that host.
type addressClaims struct {
	// certificates holds, by address, the Certificates that name it, and nodes the nodes
	// of the pool whose pods report it. Both are sorted.
	certificates map[string][]*certmanagerv1.Certificate
	nodes        map[string][]string
	// pools names the NovaComputes that exist.
	pools map[string]bool
}

// newAddressClaims collects the claims of the nodes of pool and of certs, which are the
// Certificates of every pool. A Certificate does not claim an address its node no longer
// reports, so two nodes can swap theirs. A node that reports none keeps what its
// Certificate names.
func newAddressClaims(pool string, addresses map[string][]string, certs []certmanagerv1.Certificate,
	pools map[string]bool,
) addressClaims {
	claims := addressClaims{
		certificates: map[string][]*certmanagerv1.Certificate{}, nodes: map[string][]string{}, pools: pools,
	}
	reported := make(map[string][]string, len(addresses))
	for _, node := range slices.Sorted(maps.Keys(addresses)) {
		reported[vncCertificateName(pool, node)] = addresses[node]
		for _, address := range addresses[node] {
			claims.nodes[address] = append(claims.nodes[address], node)
		}
	}
	for i := range certs {
		current, known := reported[certs[i].Name]
		for _, address := range certs[i].Spec.IPAddresses {
			if !known || slices.Contains(current, address) {
				claims.certificates[address] = append(claims.certificates[address], &certs[i])
			}
		}
	}
	for _, named := range claims.certificates {
		slices.SortFunc(named, func(a, b *certmanagerv1.Certificate) int { return strings.Compare(a.Name, b.Name) })
	}
	return claims
}

// conflict returns the first of addresses that belongs to another host than node, and
// who holds it. Between two nodes that report one address, it belongs to the node whose
// Certificate, name, names it already, and to neither of them before that.
//
// A Certificate that outlived its pool still holds its addresses, because the hosts of an
// abandoned cluster go on serving consoles. Only the node it names gets past it: that
// host can have moved to another pool.
func (c addressClaims) conflict(node, name string, addresses []string) (address, holder string) {
	for _, address := range addresses {
		named := c.certificates[address]
		for _, cert := range named {
			own := cert.Name == name
			if !c.pools[cert.Labels[novav1alpha1.VNCCertificatePoolLabel]] {
				own = slices.Contains(cert.Spec.DNSNames, node)
			}
			if !own {
				return address, "Certificate " + cert.Name
			}
		}
		if len(named) > 0 {
			continue
		}
		for _, other := range c.nodes[address] {
			if other != node {
				return address, "node " + other
			}
		}
	}
	return "", ""
}

// hostAddresses returns the host addresses of the pool's pods by node. The console
// proxy dials the first one, which the pod passes to nova-compute as
// [vnc] server_proxyclient_address. They are sorted, so the Certificate does not
// change with the order the kubelet reports them in.
func (r *NovaComputeReconciler) hostAddresses(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute,
) (map[string][]string, error) {
	reader, err := r.poolPodReader(ctx, children, cr)
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(cr.Namespace),
		client.MatchingLabels(novaComputeSelectorLabels(cr))); err != nil {
		return nil, fmt.Errorf("listing the nova-compute pods: %w", err)
	}
	addresses := map[string][]string{}
	for _, pod := range pods.Items {
		// A finished pod can carry an address its node no longer has.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, host := range pod.Status.HostIPs {
			// addressClaims compares the text of an address, which has more than one form.
			address := host.IP
			if ip := net.ParseIP(address); ip != nil {
				address = ip.String()
			}
			if !slices.Contains(addresses[pod.Spec.NodeName], address) {
				addresses[pod.Spec.NodeName] = append(addresses[pod.Spec.NodeName], address)
			}
		}
	}
	for _, ips := range addresses {
		slices.Sort(ips)
	}
	return addresses, nil
}

// deliverVNCCertificate requests the certificate of one node and copies it into the
// namespace of the pool. waiting says what cert-manager still has to write, and is
// empty once the copy is in place. Without addresses the certificate the node has is
// copied as it is. A certificate QEMU would refuse is not copied, because no guest
// starts on a host that holds one. One the console proxy would refuse is copied and
// reported: guests start with it, and only their consoles stay closed.
func (r *NovaComputeReconciler) deliverVNCCertificate(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute, pass *novaComputePass, issuer *commonv1.IssuerRefSpec,
	node string, addresses []string,
) (waiting string, err error) {
	key := client.ObjectKey{Namespace: pass.nova.Namespace, Name: vncCertificateName(cr.Name, node)}
	if len(addresses) > 0 {
		issued, err := commontls.EnsureCertificate(ctx, pass.novaChildren, r.Scheme, pass.nova,
			vncServerCertificate(cr, pass.nova, key, issuer, node, addresses))
		if err != nil {
			return "", fmt.Errorf("ensuring Certificate %s: %w", key, err)
		}
		if !issued {
			waiting = fmt.Sprintf("Waiting for cert-manager to issue Certificate %s", key)
		}
	}
	secret, missing, err := readIssuedSecret(ctx, pass.novaChildren, key)
	if err != nil {
		return "", err
	}
	if missing != "" {
		return cmp.Or(waiting, missing), nil
	}
	// The check comes before the wait, because cert-manager reports an expired
	// certificate as not ready.
	if err := checkVNCServerCertificate(secret, secret.Data[cmmeta.TLSCAKey], time.Now()); err != nil {
		return "", fmt.Errorf("QEMU would refuse the certificate in Secret %s: %w", key, err)
	}
	if waiting != "" {
		return waiting, nil
	}
	if err := r.copyVNCCertificate(ctx, children, cr, node, secret); err != nil {
		return "", err
	}
	return "", checkConsoleProxyTrust(ctx, pass, secret)
}

// checkConsoleProxyTrust reports why the console proxy would refuse the certificate in
// issued: the CA in the client Secret of the proxy did not sign it. cert-manager does
// not issue a certificate again because the key behind its Issuer changed, so the two
// Secrets can come from two CAs. Without a complete client Secret there is nothing to
// compare, and the Nova reports that on HypervisorTLSReady.
func checkConsoleProxyTrust(ctx context.Context, pass *novaComputePass, issued *corev1.Secret) error {
	key := client.ObjectKey{Namespace: pass.nova.Namespace, Name: vncClientCertificateName(pass.nova)}
	proxy, missing, err := readIssuedSecret(ctx, pass.novaChildren, key)
	if err != nil || missing != "" {
		return err
	}
	if err := checkVNCServerCertificate(issued, proxy.Data[cmmeta.TLSCAKey], time.Now()); err != nil {
		return fmt.Errorf("the console proxy refuses the certificate in Secret %s, because Secret %s holds another CA; "+
			"delete the older of the two Secrets to have it issued again: %w", client.ObjectKeyFromObject(issued), key, err)
	}
	return nil
}

// vncServerCertificate renders the certificate of one node. The console proxy checks
// the address it dialled, which is one of addresses. The certificate has no common
// name, because X.509 limits one to 64 characters and a node name can be longer.
func vncServerCertificate(cr *novav1alpha1.NovaCompute, nova *novav1alpha1.Nova, key client.ObjectKey,
	issuer *commonv1.IssuerRefSpec, node string, addresses []string,
) *certmanagerv1.Certificate {
	pool := map[string]string{novav1alpha1.VNCCertificatePoolLabel: cr.Name}
	labels := commonLabels(nova)
	maps.Copy(labels, pool)
	cert := vncCertificate(key, labels, issuer, certmanagerv1.UsageServerAuth)
	cert.Spec.IPAddresses = addresses
	cert.Spec.DNSNames = []string{node}
	cert.Spec.SecretTemplate = &certmanagerv1.CertificateSecretTemplate{Labels: pool}
	return cert
}

// checkVNCServerCertificate reports why the certificate in secret cannot be used with
// the CA file caFile at the given time: a key that does not belong to the certificate, a
// CA file without the self-signed root of the certificate, and a certificate that is not
// valid at that time.
func checkVNCServerCertificate(secret *corev1.Secret, caFile []byte, at time.Time) error {
	pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return fmt.Errorf("reading tls.crt and tls.key: %w", err)
	}
	options := x509.VerifyOptions{
		Roots:         x509.NewCertPool(),
		Intermediates: x509.NewCertPool(),
		CurrentTime:   at,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	rooted := false
	for block, rest := pem.Decode(caFile); block != nil; block, rest = pem.Decode(rest) {
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("reading ca.crt: %w", err)
		}
		if ca.CheckSignatureFrom(ca) != nil {
			options.Intermediates.AddCert(ca)
			continue
		}
		options.Roots.AddCert(ca)
		rooted = true
	}
	if !rooted {
		return errors.New("ca.crt holds no self-signed CA certificate")
	}
	for _, der := range pair.Certificate[1:] {
		intermediate, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("reading tls.crt: %w", err)
		}
		options.Intermediates.AddCert(intermediate)
	}
	if _, err := pair.Leaf.Verify(options); err != nil {
		return fmt.Errorf("verifying tls.crt against ca.crt: %w", err)
	}
	return nil
}

// copyVNCCertificate writes the three files of issued into the Secret the agent of node
// reads, in the namespace and on the cluster of the pool. A Secret of that name that has
// another controller is refused. One without a controller is refused on a target cluster
// and taken over on the management cluster, as Claim does with every child.
func (r *NovaComputeReconciler) copyVNCCertificate(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute, node string, issued *corev1.Secret,
) error {
	key := client.ObjectKey{Namespace: cr.Namespace, Name: vncCertificateCopyPrefix + node}
	data := make(map[string][]byte, len(issuedSecretKeys))
	for _, name := range issuedSecretKeys {
		data[name] = issued.Data[name]
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Type:       corev1.SecretTypeTLS,
	}
	// CreateOrUpdate does not say which of its steps failed.
	step := "getting"
	if _, err := controllerutil.CreateOrUpdate(ctx, children, secret, func() error {
		claim, write := "claiming", "creating"
		if secret.ResourceVersion != "" {
			claim, write = "refusing to overwrite", "updating"
		}
		step = claim
		if err := commonmulticluster.Claim(children, r.Scheme, cr, secret); err != nil {
			return err
		}
		step = write
		metav1.SetMetaDataLabel(&secret.ObjectMeta, novav1alpha1.VNCCertificatePoolLabel, cr.Name)
		secret.Data = data
		return nil
	}); err != nil {
		return fmt.Errorf("%s Secret %s: %w", step, key, err)
	}
	return nil
}

// deleteUnusedVNCCertificates deletes what carries the label of this pool and no node in
// keep needs: the Certificates, then the Secrets cert-manager issued for them, then the
// copies. It goes by the names of keep and not by what a list lacks, because the lists
// come from a cache. An issued Secret stays while its Certificate does, because
// cert-manager would issue it again. served tells whether the cluster of the Nova can
// hold a Certificate.
func (r *NovaComputeReconciler) deleteUnusedVNCCertificates(ctx context.Context, children client.Client,
	cr *novav1alpha1.NovaCompute, pass *novaComputePass, served bool, certs []certmanagerv1.Certificate, keep []string,
) []error {
	var errs []error
	fail := func(err error, object client.ObjectKey) {
		log.FromContext(ctx).Error(err, "unable to delete an unused VNC server certificate", "object", object)
		errs = append(errs, err)
	}
	pool := client.MatchingLabels{novav1alpha1.VNCCertificatePoolLabel: cr.Name}
	certificates, copies := map[string]bool{}, map[string]bool{}
	for _, node := range keep {
		certificates[vncCertificateName(cr.Name, node)] = true
		copies[vncCertificateCopyPrefix+node] = true
	}

	for i := range certs {
		cert, key := &certs[i], client.ObjectKeyFromObject(&certs[i])
		if cert.Labels[novav1alpha1.VNCCertificatePoolLabel] != cr.Name || certificates[cert.Name] {
			continue
		}
		kept, err := commontls.DeleteCertificate(ctx, pass.novaChildren, r.Scheme, pass.nova, key, "VNC server Certificate")
		if err != nil {
			fail(err, key)
		}
		if err != nil || kept {
			certificates[cert.Name] = true
		}
	}

	if served {
		var issued corev1.SecretList
		if err := pass.novaChildren.List(ctx, &issued, client.InNamespace(pass.nova.Namespace), pool); err != nil {
			fail(fmt.Errorf("listing the issued VNC server certificates: %w", err), client.ObjectKey{Namespace: pass.nova.Namespace})
		}
		for i := range issued.Items {
			key := client.ObjectKeyFromObject(&issued.Items[i])
			if certificates[key.Name] {
				continue
			}
			if err := deleteIssuedSecret(ctx, pass.novaChildren, key); err != nil {
				fail(err, key)
			}
		}
	}

	var copied corev1.SecretList
	if err := children.List(ctx, &copied, client.InNamespace(cr.Namespace), pool); err != nil {
		fail(fmt.Errorf("listing the copies of the VNC server certificates: %w", err), client.ObjectKey{Namespace: cr.Namespace})
	}
	for i := range copied.Items {
		secret, key := &copied.Items[i], client.ObjectKeyFromObject(&copied.Items[i])
		if copies[secret.Name] {
			continue
		}
		// This leaves out the issued Secrets, which nobody owns.
		owned, err := commonmulticluster.Controls(r.Scheme, cr, secret)
		if err == nil && owned {
			err = client.IgnoreNotFound(children.Delete(ctx, secret))
		}
		if err != nil {
			fail(fmt.Errorf("deleting Secret %s: %w", key, err), key)
		}
	}
	return errs
}
