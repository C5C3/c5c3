// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commontls "github.com/c5c3/cobaltcore/internal/common/tls"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// The reasons ReconcileTLS writes on the TLS condition.
const (
	// ReasonTLSNotRequired: the database block says tls.mode disabled, or names
	// an external host and turns no TLS on.
	ReasonTLSNotRequired = "NotRequired"
	// ReasonTLSExternallyManaged: the block names the Secrets itself, those of
	// an external host or a client certificate of its own for a MariaDB.
	ReasonTLSExternallyManaged = "ExternallyManaged"
	// ReasonTLSServerVerified: the pods verify the server and present no client
	// certificate, because the MariaDB names no issuer for one.
	ReasonTLSServerVerified = "ServerVerified"
	// ReasonCertificateIssued: the pods verify the server and present the client
	// certificate the condition message names.
	ReasonCertificateIssued = "CertificateIssued"
	// ReasonCertificatePending: cert-manager has not issued the client
	// certificate yet, or the Secret that clientCertSecretRef names does not
	// exist or holds no tls.crt or tls.key.
	ReasonCertificatePending = "CertificatePending"
	// ReasonCertificateError: the client Certificate cannot be applied, or the
	// block names it while the MariaDB names no issuer for it.
	ReasonCertificateError = "CertificateError"
	// ReasonMissingCertificateRefs: TLS is enabled on an external host without a
	// CA bundle Secret, in a CR stored before admission demanded one.
	ReasonMissingCertificateRefs = "MissingCertificateRefs"
	// ReasonDatabaseNotFound: the MariaDB that clusterRef names does not exist.
	ReasonDatabaseNotFound = "DatabaseNotFound"
	// ReasonDatabaseServesNoTLS: the MariaDB, or the MaxScale in front of it,
	// serves no TLS and the block does not ask for clear text.
	ReasonDatabaseServesNoTLS = "DatabaseServesNoTLS"
	// ReasonWaitingForCABundle: the Secret with the server's CA does not exist
	// yet or holds no ca.crt.
	ReasonWaitingForCABundle = "WaitingForCABundle"
	// ReasonDatabaseLookupFailed: the API server answered a read of the MariaDB,
	// the MaxScale or a Secret with an error.
	ReasonDatabaseLookupFailed = "DatabaseLookupFailed"
)

// CABundleSecretSuffix follows the name of a MariaDB or a MaxScale in the name of the
// Secret mariadb-operator keeps the CA bundle of the instance in.
const CABundleSecretSuffix = "-ca-bundle"

// ClientCertificateName returns the name of the client Certificate an operator
// issues for the instance, and of the Secret cert-manager writes it into.
func ClientCertificateName(instanceName string) string { return instanceName + "-db-client" }

// maxCommonNameLength is the longest X.509 common name (RFC 5280, ub-common-name).
const maxCommonNameLength = 64

// CertificateGVK is the kind of an issued client certificate. An operator that
// runs ReconcileTLS probes for it at setup and lists it among its remote child
// kinds.
var CertificateGVK = certmanagerv1.SchemeGroupVersion.WithKind(certmanagerv1.CertificateKind)

// TLSBlock is one database block of a CR.
type TLSBlock struct {
	// Path is the block's field path in the CR, such as "spec.database".
	Path string
	// Database is the block.
	Database *commonv1.DatabaseSpec
	// Status is the status field that receives the resolved TLS. A block that is
	// not ready leaves it unchanged.
	Status **commonv1.DatabaseTLSStatus
	// CertificateName names the client Certificate the operator issues for the
	// block, and the Secret cert-manager writes it into.
	CertificateName string
}

// TLSFlowParams carries everything ReconcileTLS needs.
type TLSFlowParams struct {
	// Client reads and writes the cluster that runs the CR's children.
	Client client.Client
	Scheme *runtime.Scheme
	// Owner is the CR that owns the client Certificates. Its name is their
	// common name.
	Owner client.Object
	// Labels are set on a Certificate at its creation.
	Labels map[string]string
	// Blocks are the CR's database blocks, in the order the condition reports
	// them.
	Blocks []TLSBlock
	// CertManagerAvailable is the setup-time answer to whether the local cluster
	// serves the Certificate kind. A target cluster is asked on every pass.
	CertManagerAvailable bool
	// Conditions is the CR's condition slice, changed in place.
	Conditions *[]metav1.Condition
	// Generation is set on the condition.
	Generation int64
	// ConditionType is the condition the flow reports on.
	ConditionType string
	// RequeueAfter is the polling interval of every state that waits.
	RequeueAfter time.Duration
}

// tlsOutcome is what the resolution of one block reports. A nil status means
// that the block is not ready.
type tlsOutcome struct {
	status  *commonv1.DatabaseTLSStatus
	reason  string
	message string
	err     error
}

// ReconcileTLS decides, per database block, how the CR's pods connect to the
// database, writes the decision into the block's status field and reports it on
// one condition. Every later step reads the status and never spec.
//
// A block with a clusterRef takes everything from the MariaDB: verify-full, the
// CA bundle that mariadb-operator keeps beside the instance (or beside the
// MaxScale the connection goes through), and a client certificate from the
// MariaDB's client issuer when it names one. The block's tls fields override
// each of them. A block with a host uses the Secrets its tls block names.
//
// The condition turns True once every block is ready. Until then it reports the
// first block that is not, and the flow returns a requeue or an error, so the
// caller's pipeline stops before it renders a connection string. The flow never
// falls back to clear text: a MariaDB that serves no TLS stops the CR until it
// does, or until the block says tls.mode disabled.
//
// A client Certificate the flow issued earlier is deleted once its block is
// ready without it.
func ReconcileTLS(ctx context.Context, p TLSFlowParams) (ctrl.Result, error) {
	var (
		ready    []string
		first    tlsOutcome
		notReady *tlsOutcome
		errs     []error
	)
	for i, block := range p.Blocks {
		out := reconcileTLSBlock(ctx, p, block)
		if len(p.Blocks) > 1 {
			out.message = block.Path + ": " + out.message
		}
		if i == 0 {
			first = out
		}
		if out.status == nil {
			if notReady == nil {
				notReady = &out
			}
			errs = append(errs, out.err)
			continue
		}
		*block.Status = out.status
		ready = append(ready, out.message)
	}

	if notReady != nil {
		p.setCondition(metav1.ConditionFalse, notReady.reason, notReady.message)
		if err := errors.Join(errs...); err != nil {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Info("database TLS not ready; requeuing",
			"reason", notReady.reason, "message", notReady.message)
		return ctrl.Result{RequeueAfter: p.RequeueAfter}, nil
	}
	p.setCondition(metav1.ConditionTrue, first.reason, strings.Join(ready, "; "))
	return ctrl.Result{}, nil
}

func (p TLSFlowParams) setCondition(status metav1.ConditionStatus, reason, message string) {
	conditions.SetCondition(p.Conditions, metav1.Condition{
		Type:               p.ConditionType,
		Status:             status,
		ObservedGeneration: p.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// reconcileTLSBlock resolves one block and brings its client Certificate in
// line with the result.
func reconcileTLSBlock(ctx context.Context, p TLSFlowParams, block TLSBlock) tlsOutcome {
	out := resolveTLSBlock(ctx, p, block)
	if out.status == nil || out.reason == ReasonCertificateIssued {
		return out
	}
	if err := deleteIssuedCertificate(ctx, p, block.CertificateName); err != nil {
		reason := ReasonCertificateError
		if errors.Is(err, errCertificateProbe) {
			reason = multicluster.CapabilityProbeFailed
		}
		return tlsOutcome{reason: reason, message: err.Error(), err: err}
	}
	return out
}

func resolveTLSBlock(ctx context.Context, p TLSFlowParams, block TLSBlock) tlsOutcome {
	db := block.Database
	if db.TLS != nil && db.TLS.Mode == commonv1.DisabledDatabaseTLSMode {
		return tlsOutcome{
			status:  DeclaredTLS(db),
			reason:  ReasonTLSNotRequired,
			message: "Database TLS is disabled in the CR; the connection is in clear text",
		}
	}
	if db.ClusterRef == nil {
		return resolveHostTLS(ctx, p, db)
	}
	return resolveMariaDBTLS(ctx, p, block)
}

// resolveHostTLS resolves a block that names an external host. Nothing in the
// cluster describes that server, so the block's own fields are all there is.
func resolveHostTLS(ctx context.Context, p TLSFlowParams, db *commonv1.DatabaseSpec) tlsOutcome {
	status := DeclaredTLS(db)
	if !status.IsEnabled() {
		return tlsOutcome{
			status:  status,
			reason:  ReasonTLSNotRequired,
			message: fmt.Sprintf("Database TLS is not enabled for host %q; the connection is in clear text", db.Host),
		}
	}
	if status.CABundleSecretName == "" {
		err := fmt.Errorf("database TLS is enabled (mode %q) for host %q, but tls.caBundleSecretRef.name is empty",
			status.Mode, db.Host)
		return tlsOutcome{reason: ReasonMissingCertificateRefs, message: err.Error(), err: err}
	}
	if out := awaitSecretKeys(ctx, p, ReasonWaitingForCABundle, status.CABundleSecretName, TLSCAFileName); out != nil {
		return *out
	}
	message := fmt.Sprintf("Database TLS verifies host %q against Secret %q", db.Host, status.CABundleSecretName)
	if status.ClientCertSecretName != "" {
		if out := awaitNamedClientCertificate(ctx, p, status.ClientCertSecretName); out != nil {
			return *out
		}
		message += fmt.Sprintf(" and presents the client certificate in Secret %q", status.ClientCertSecretName)
	}
	return tlsOutcome{status: status, reason: ReasonTLSExternallyManaged, message: message}
}

// resolveMariaDBTLS resolves a block that names a MariaDB of the cluster.
func resolveMariaDBTLS(ctx context.Context, p TLSFlowParams, block TLSBlock) tlsOutcome {
	db, namespace := block.Database, p.Owner.GetNamespace()
	key := client.ObjectKey{Namespace: namespace, Name: db.ClusterRef.Name}
	mariadb := &mariadbv1alpha1.MariaDB{}
	if err := p.Client.Get(ctx, key, mariadb); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return tlsOutcome{
				reason:  ReasonDatabaseNotFound,
				message: fmt.Sprintf("MariaDB %s, which %s.clusterRef names, does not exist", key, block.Path),
			}
		}
		return lookupFailed(fmt.Errorf("getting MariaDB %s: %w", key, err))
	}

	serving, servesTLS, err := servingInstance(ctx, p.Client, db, mariadb)
	if err != nil {
		return lookupFailed(err)
	}
	if !servesTLS {
		return tlsOutcome{
			reason: ReasonDatabaseServesNoTLS,
			message: fmt.Sprintf("%s serves no TLS. Set its spec.tls.enabled to true, "+
				"or set %s.tls.mode to disabled for a clear-text connection", serving.description, block.Path),
		}
	}

	status := &commonv1.DatabaseTLSStatus{
		Mode:               commonv1.DerivedDatabaseTLSMode,
		CABundleSecretName: serving.caBundleSecretName(db),
	}
	if db.TLS != nil {
		// A block stored before its operator's webhook filled an empty mode
		// carries what the webhook would write.
		status.Mode = db.TLS.Mode
		if status.Mode == "" {
			status.Mode = commonv1.DefaultDatabaseTLSMode
		}
	}
	awaitCABundle := func() *tlsOutcome {
		return awaitSecretKeys(ctx, p, ReasonWaitingForCABundle, status.CABundleSecretName, TLSCAFileName)
	}
	if status.CABundleSecretName == block.CertificateName {
		// The block takes the CA from the Secret of the client certificate. The
		// Certificate requested below fills it, so waiting here would never end.
		out := resolveClientCertificate(ctx, p, block, mariadb, status, serving.description)
		if out.status != nil {
			if missing := awaitCABundle(); missing != nil {
				return *missing
			}
		}
		return out
	}
	if out := awaitCABundle(); out != nil {
		return *out
	}
	return resolveClientCertificate(ctx, p, block, mariadb, status, serving.description)
}

// resolveClientCertificate decides which client certificate the pods present to
// mariadb, issues it when it is the operator's own, and completes status with it.
// server describes the resource the pods connect to.
func resolveClientCertificate(ctx context.Context, p TLSFlowParams, block TLSBlock, mariadb *mariadbv1alpha1.MariaDB,
	status *commonv1.DatabaseTLSStatus, server string,
) tlsOutcome {
	verified := fmt.Sprintf("Database TLS verifies %s against Secret %q", server, status.CABundleSecretName)
	named := block.Database.TLS.ClientCertSecretName()
	if named != "" && named != block.CertificateName {
		if out := awaitNamedClientCertificate(ctx, p, named); out != nil {
			return *out
		}
		status.ClientCertSecretName = named
		return tlsOutcome{
			status:  status,
			reason:  ReasonTLSExternallyManaged,
			message: fmt.Sprintf("%s and presents the client certificate in Secret %q", verified, named),
		}
	}
	if mariadb.Spec.TLS == nil || mariadb.Spec.TLS.ClientCertIssuerRef == nil {
		if named != "" {
			return tlsOutcome{
				reason: ReasonCertificateError,
				message: fmt.Sprintf("%s.tls.clientCertSecretRef names %q, the certificate the operator issues, "+
					"but MariaDB %s names no spec.tls.clientCertIssuerRef to issue it from",
					block.Path, named, client.ObjectKeyFromObject(mariadb)),
			}
		}
		return tlsOutcome{status: status, reason: ReasonTLSServerVerified, message: verified}
	}

	if out := awaitClientCertificate(ctx, p, block.CertificateName, mariadb.Spec.TLS); out != nil {
		return *out
	}
	status.ClientCertSecretName = block.CertificateName
	return tlsOutcome{
		status:  status,
		reason:  ReasonCertificateIssued,
		message: fmt.Sprintf("%s and presents client Certificate %q", verified, block.CertificateName),
	}
}

// tlsInstance is the resource whose certificate the pods see.
type tlsInstance struct {
	name string
	// description names the resource and, for a MaxScale, the MariaDB behind it.
	description string
}

// caBundleSecretName returns the Secret whose ca.crt verifies the instance for the
// clients of db: the one an enabled tls block names, and otherwise the one
// mariadb-operator keeps beside the instance.
func (i tlsInstance) caBundleSecretName(db *commonv1.DatabaseSpec) string {
	if name := db.TLS.CABundleSecretName(); name != "" && db.TLS.Mode != commonv1.DisabledDatabaseTLSMode {
		return name
	}
	return i.name + CABundleSecretSuffix
}

// ServerCABundle returns the name of the Secret whose ca.crt verifies the server a
// client of db reaches, whether or not db itself turns TLS on. The name is empty when
// that server serves no TLS. db names a MariaDB, which has to exist in namespace.
func ServerCABundle(ctx context.Context, c client.Reader, db *commonv1.DatabaseSpec, namespace string) (string, error) {
	key := client.ObjectKey{Namespace: namespace, Name: db.ClusterRef.Name}
	mariadb := &mariadbv1alpha1.MariaDB{}
	if err := c.Get(ctx, key, mariadb); err != nil {
		return "", fmt.Errorf("getting MariaDB %s: %w", key, err)
	}
	serving, servesTLS, err := servingInstance(ctx, c, db, mariadb)
	if err != nil || !servesTLS {
		return "", err
	}
	return serving.caBundleSecretName(db), nil
}

// servingInstance returns the resource that terminates the connection of db,
// the MaxScale of a RouteMaxScale and mariadb on every other route, and whether
// it serves TLS. mariadb-operator writes its defaults into spec, and the two
// kinds differ: an unset spec.tls enables TLS on a MariaDB, and on a MaxScale
// only when its MariaDB requires TLS.
func servingInstance(ctx context.Context, c client.Reader, db *commonv1.DatabaseSpec,
	mariadb *mariadbv1alpha1.MariaDB,
) (tlsInstance, bool, error) {
	instance := tlsInstance{name: mariadb.Name, description: "MariaDB " + client.ObjectKeyFromObject(mariadb).String()}
	servesTLS := mariadb.Spec.TLS == nil || mariadb.Spec.TLS.Enabled
	ep, err := ResolveEndpoint(ctx, c, db, mariadb.Namespace)
	if err != nil {
		return tlsInstance{}, false, fmt.Errorf("resolving database endpoint: %w", err)
	}
	if ep.Route != RouteMaxScale {
		return instance, servesTLS, nil
	}

	key := client.ObjectKey{Namespace: mariadb.Namespace, Name: ep.MaxScale}
	mxs := &mariadbv1alpha1.MaxScale{}
	if err := c.Get(ctx, key, mxs); err != nil {
		return tlsInstance{}, false, fmt.Errorf("getting MaxScale %s: %w", key, err)
	}
	instance = tlsInstance{name: key.Name, description: fmt.Sprintf("MaxScale %s of %s", key, instance.description)}
	if mxs.Spec.TLS == nil {
		return instance, mariadb.IsTLSRequired(), nil
	}
	return instance, mxs.Spec.TLS.Enabled, nil
}

// awaitSecretKeys returns nil once Secret name carries a value under every key,
// and the outcome that reports what is missing under reason until then.
func awaitSecretKeys(ctx context.Context, p TLSFlowParams, reason, name string, keys ...string) *tlsOutcome {
	key := client.ObjectKey{Namespace: p.Owner.GetNamespace(), Name: name}
	secret := &corev1.Secret{}
	if err := p.Client.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return &tlsOutcome{reason: reason, message: fmt.Sprintf("Waiting for Secret %s", key)}
		}
		out := lookupFailed(fmt.Errorf("getting Secret %s: %w", key, err))
		return &out
	}
	for _, k := range keys {
		if len(secret.Data[k]) == 0 {
			return &tlsOutcome{reason: reason, message: fmt.Sprintf("Waiting for key %q in Secret %s", k, key)}
		}
	}
	return nil
}

// awaitNamedClientCertificate returns nil once the Secret a block names as its
// client certificate holds the key pair. The kubelet starts no pod that projects a
// missing Secret or key.
func awaitNamedClientCertificate(ctx context.Context, p TLSFlowParams, name string) *tlsOutcome {
	return awaitSecretKeys(ctx, p, ReasonCertificatePending, name, TLSCertFileName, TLSKeyFileName)
}

// awaitClientCertificate ensures the client Certificate and returns nil once its
// Secret holds the key pair. Usages and common name are those of a TLS client;
// MariaDB maps the connection to a user by its password, not by the name.
func awaitClientCertificate(ctx context.Context, p TLSFlowParams, name string, tls *mariadbv1alpha1.TLS) *tlsOutcome {
	commonName := p.Owner.GetName()
	cert := &certmanagerv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: p.Owner.GetNamespace(),
			Labels:    p.Labels,
		},
		Spec: certmanagerv1.CertificateSpec{
			SecretName: name,
			CommonName: commonName[:min(len(commonName), maxCommonNameLength)],
			IssuerRef:  *tls.ClientCertIssuerRef,
			Usages: []certmanagerv1.KeyUsage{
				certmanagerv1.UsageClientAuth,
				certmanagerv1.UsageDigitalSignature,
				certmanagerv1.UsageKeyEncipherment,
			},
		},
	}
	issued, err := commontls.EnsureCertificate(ctx, p.Client, p.Scheme, p.Owner, cert)
	if err != nil {
		err = fmt.Errorf("ensuring database client Certificate %s/%s: %w", cert.Namespace, cert.Name, err)
		return &tlsOutcome{reason: ReasonCertificateError, message: err.Error(), err: err}
	}
	if !issued {
		return &tlsOutcome{
			reason:  ReasonCertificatePending,
			message: fmt.Sprintf("Waiting for cert-manager to issue database client Certificate %q", name),
		}
	}
	return awaitSecretKeys(ctx, p, ReasonCertificatePending, name, TLSCertFileName, TLSKeyFileName)
}

// errCertificateProbe marks an error of the question whether the cluster serves
// the Certificate kind.
var errCertificateProbe = errors.New("probing the target cluster for the Certificate kind")

// deleteIssuedCertificate deletes Certificate name if the owner controls it, and
// with it the Secret cert-manager wrote, which the Certificate owns. A
// Certificate of that name that somebody else created stays. A cluster that does
// not serve the kind has none.
func deleteIssuedCertificate(ctx context.Context, p TLSFlowParams, name string) error {
	serves, err := multicluster.ChildrenServeKind(p.Client, p.CertManagerAvailable, CertificateGVK)
	if err != nil {
		return fmt.Errorf("%w: %w", errCertificateProbe, err)
	}
	if !serves {
		return nil
	}

	key := client.ObjectKey{Namespace: p.Owner.GetNamespace(), Name: name}
	cert := &certmanagerv1.Certificate{}
	if err := p.Client.Get(ctx, key, cert); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting database client Certificate %s: %w", key, err)
	}
	owned, err := multicluster.Controls(p.Scheme, p.Owner, cert)
	if err != nil {
		return fmt.Errorf("checking the owner of database client Certificate %s: %w", key, err)
	}
	if !owned {
		return nil
	}
	if err := client.IgnoreNotFound(p.Client.Delete(ctx, cert)); err != nil {
		return fmt.Errorf("deleting database client Certificate %s: %w", key, err)
	}
	return nil
}

func lookupFailed(err error) tlsOutcome {
	return tlsOutcome{reason: ReasonDatabaseLookupFailed, message: err.Error(), err: err}
}

// DeclaredTLS returns the TLS a database block states itself, without a look at
// the server: the mode and the Secrets of an enabled tls block, and mode
// disabled otherwise. It is the whole answer for a block with a host.
func DeclaredTLS(db *commonv1.DatabaseSpec) *commonv1.DatabaseTLSStatus {
	if !db.TLS.IsEnabled() {
		return &commonv1.DatabaseTLSStatus{Mode: commonv1.DisabledDatabaseTLSMode}
	}
	return &commonv1.DatabaseTLSStatus{
		Mode:                 db.TLS.Mode,
		CABundleSecretName:   db.TLS.CABundleSecretName(),
		ClientCertSecretName: db.TLS.ClientCertSecretName(),
	}
}

// TLSVolumeAndMount returns the volume with the database TLS files of a pod and
// its read-only mount at mountPath: ca.crt, and tls.crt with tls.key when a
// client certificate is resolved. They are the files the ssl_* parameters of the
// connection string name through TLSFilePaths(mountPath, tls). tls must be
// enabled.
//
// The files have mode 0400. The openstack user reads them through the pod's
// fsGroup (deployment.OpenStackUID), which every caller has to set: without it
// they stay root:root and the container cannot read the client key.
func TLSVolumeAndMount(volumeName, mountPath string, tls *commonv1.DatabaseTLSStatus) (corev1.Volume, corev1.VolumeMount) {
	sources := []corev1.VolumeProjection{secretProjection(tls.CABundleSecretName, TLSCAFileName)}
	if tls.ClientCertSecretName != "" {
		sources = append(sources, secretProjection(tls.ClientCertSecretName, TLSCertFileName, TLSKeyFileName))
	}
	volume := corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{DefaultMode: ptr.To(int32(0o400)), Sources: sources},
		},
	}
	return volume, corev1.VolumeMount{Name: volumeName, MountPath: mountPath, ReadOnly: true}
}

// secretProjection projects keys of Secret name under their own names.
func secretProjection(name string, keys ...string) corev1.VolumeProjection {
	items := make([]corev1.KeyToPath, 0, len(keys))
	for _, key := range keys {
		items = append(items, corev1.KeyToPath{Key: key, Path: key})
	}
	return corev1.VolumeProjection{Secret: &corev1.SecretProjection{
		LocalObjectReference: corev1.LocalObjectReference{Name: name},
		Items:                items,
	}}
}
