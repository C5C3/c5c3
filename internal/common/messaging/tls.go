// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// ReasonMessagingServesNoTLS is the readiness-condition reason set while the
	// RabbitmqCluster that clusterRef names has no spec.tls.secretName and the
	// messaging block does not say tls.mode disabled.
	ReasonMessagingServesNoTLS = "MessagingServesNoTLS"
	// ReasonMessagingCANotAvailable is the readiness-condition reason set while the
	// Secret with the server certificate of the RabbitmqCluster does not exist or
	// holds no ca.crt, and the messaging block names no bundle of its own.
	ReasonMessagingCANotAvailable = "MessagingCANotAvailable"
)

// TLSRecheckInterval is how often a consumer of a managed bus looks at the
// RabbitmqCluster again. The service operators do not watch that kind, because a
// cluster may not serve it, so a changed spec.tls is noticed by this poll.
const TLSRecheckInterval = 5 * time.Minute

// BrokerCASecretKey is the key of the CA bundle in the Secret BrokerCASecretName
// names and in the server certificate Secret of a RabbitmqCluster.
const BrokerCASecretKey = "ca.crt"

// The section and the keys of oslo.messaging that spec.messaging.tls owns.
const (
	rabbitSectionName       = "oslo_messaging_rabbit"
	rabbitSSLKey            = "ssl"
	rabbitSSLCAFileKey      = "ssl_ca_file"
	rabbitVerifyHostnameKey = "ssl_enforce_hostname_verification"
)

var rabbitTLSKeys = []string{rabbitSSLKey, rabbitSSLCAFileKey, rabbitVerifyHostnameKey}

// BrokerCASecretName returns the name of the Secret that holds the CA bundle a
// service operator derived from the RabbitmqCluster ("<instanceName>-broker-ca").
func BrokerCASecretName(instanceName string) string {
	return instanceName + "-broker-ca"
}

// RabbitmqClusterTLSSecretName returns spec.tls.secretName of a RabbitmqCluster, the
// Secret with the certificate of its TLS listeners. It is empty for a broker that
// serves no TLS.
func RabbitmqClusterTLSSecretName(cluster *unstructured.Unstructured) string {
	return nestedString(cluster, "spec", "tls", "secretName")
}

// TLSResolution is the answer of ResolveTLS. Either Status is set, or Reason and
// Message say what the bus lacks.
type TLSResolution struct {
	// Status is the transport the consumer uses.
	Status *commonv1.MessagingTLSStatus
	// CABundle is the bundle derived from the RabbitmqCluster. The caller writes it
	// into the Secret that Status names. It is nil when the block names a bundle of
	// its own and when the connection is in clear text.
	CABundle []byte
	// Reason is the condition reason of a bus that is not ready for the block.
	Reason string
	// Message goes with Reason.
	Message string

	// cluster is the RabbitmqCluster the answer comes from, nil when none was read.
	cluster *unstructured.Unstructured
}

// ResolveTLS decides how a consumer connects to the bus that m declares. c reads
// namespace, the namespace of the messaging block, and instanceName names the
// Secret a derived bundle goes into. ResolveTLS writes nothing.
//
// A clusterRef bus takes its TLS from the RabbitmqCluster: the consumer verifies the
// certificate chain and the host name, against the ca.crt beside the server
// certificate or against the bundle the block names. The answer never falls back to
// clear text. A RabbitmqCluster without spec.tls.secretName gives the reason
// MessagingServesNoTLS until it serves TLS or the block says tls.mode disabled. A
// secretRef bus takes everything from the block, because nothing in the cluster
// describes that broker.
//
// An error is a failed read, or a spec that admission refuses.
func ResolveTLS(ctx context.Context, c client.Reader, m *commonv1.MessagingSpec, namespace, instanceName string,
) (TLSResolution, error) {
	if m == nil {
		return TLSResolution{}, errMessagingSpecNil
	}
	if m.ClusterRef == nil && m.SecretRef == nil {
		return TLSResolution{}, errMessagingSpecEmpty
	}
	if m.TLS.IsDisabled() || (m.ClusterRef == nil && m.TLS == nil) {
		return TLSResolution{Status: &commonv1.MessagingTLSStatus{}}, nil
	}

	named := m.TLS.CABundleRef()
	if m.ClusterRef == nil {
		if named == nil {
			return TLSResolution{}, errBrownfieldCAMissing
		}
		return TLSResolution{
			Status: verifiedAgainst(*named, m.TLS.Mode == commonv1.MessagingTLSModeVerifyFull),
		}, nil
	}

	key := client.ObjectKey{Namespace: namespace, Name: m.ClusterRef.Name}
	cluster, err := getRabbitmqCluster(ctx, c, key)
	if err != nil {
		return TLSResolution{}, err
	}
	if cluster == nil {
		return TLSResolution{
			Reason:  ReasonWaitingForMessagingCredentials,
			Message: clusterNotFoundMessage(key),
		}, nil
	}
	secretName := RabbitmqClusterTLSSecretName(cluster)
	if secretName == "" {
		return TLSResolution{
			Reason: ReasonMessagingServesNoTLS,
			Message: fmt.Sprintf("RabbitmqCluster %s serves no TLS. Set its spec.tls.secretName, or set tls.mode "+
				"to disabled in the messaging block for a clear-text connection", key),
		}, nil
	}
	if named != nil {
		return TLSResolution{Status: verifiedAgainst(*named, true), cluster: cluster}, nil
	}

	bundle, missing, err := ServerCABundle(ctx, c, client.ObjectKey{Namespace: namespace, Name: secretName})
	if err != nil {
		return TLSResolution{}, err
	}
	if missing != "" {
		return TLSResolution{
			Reason: ReasonMessagingCANotAvailable,
			Message: fmt.Sprintf("%s, which holds the server certificate of RabbitmqCluster %s. "+
				"Name a CA bundle of your own in tls.caBundleSecretRef if the certificate comes without its CA",
				missing, key),
		}, nil
	}
	return TLSResolution{
		Status: verifiedAgainst(
			commonv1.SecretRefSpec{Name: BrokerCASecretName(instanceName), Key: BrokerCASecretKey}, true),
		CABundle: bundle,
		cluster:  cluster,
	}, nil
}

// verifiedAgainst is the status of an encrypted connection that verifies the broker
// against the bundle ref names. An empty key means ca.crt: not every defaulting
// webhook fills it.
func verifiedAgainst(ref commonv1.SecretRefSpec, verifyHostname bool) *commonv1.MessagingTLSStatus {
	status := &commonv1.MessagingTLSStatus{
		Enabled:            true,
		VerifyHostname:     verifyHostname,
		CABundleSecretName: ref.Name,
		CABundleSecretKey:  ref.Key,
	}
	if status.CABundleSecretKey == "" {
		status.CABundleSecretKey = BrokerCASecretKey
	}
	return status
}

// ServerCABundle reads the CA beside the server certificate in Secret key, the one
// spec.tls.secretName of a RabbitmqCluster names. A non-empty missing says what the
// Secret lacks, and the bundle is nil then.
func ServerCABundle(ctx context.Context, c client.Reader, key client.ObjectKey) (bundle []byte, missing string, err error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("Secret %s does not exist", key), nil
		}
		return nil, "", fmt.Errorf("reading the RabbitmqCluster server certificate Secret %s: %w", key, err)
	}
	if bundle = secret.Data[BrokerCASecretKey]; len(bundle) == 0 {
		return nil, fmt.Sprintf("Secret %s holds no %s", key, BrokerCASecretKey), nil
	}
	return bundle, "", nil
}

// CAVolumeAndMount projects the CA bundle that tls, an enabled status.messagingTLS,
// names read-only at mountPath. The file is always called ca.crt, whatever key the
// bundle is stored under, because the ssl_ca_file a renderer passes to RabbitSection
// names that file.
func CAVolumeAndMount(volumeName, mountPath string, tls *commonv1.MessagingTLSStatus) (corev1.Volume, corev1.VolumeMount) {
	volume := corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  tls.CABundleSecretName,
				DefaultMode: ptr.To(int32(0o444)),
				Items:       []corev1.KeyToPath{{Key: tls.CABundleSecretKey, Path: BrokerCASecretKey}},
			},
		},
	}
	return volume, corev1.VolumeMount{Name: volumeName, MountPath: mountPath, ReadOnly: true}
}

// RejectTLSQuery refuses a transport URL whose query sets one of the options
// spec.messaging.tls owns. oslo.messaging lets the query override the options of its
// driver group, so "?ssl=0" would turn off the encryption the block asks for. A query
// that does not parse is refused as well, because Python may read an option out of
// it. The error never quotes the URL, which carries the broker password.
func RejectTLSQuery(transportURL string) error {
	parsed, err := url.Parse(transportURL)
	if err != nil {
		return errors.New("transport URL does not parse")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return errors.New("the query of the transport URL does not parse")
	}
	for _, key := range rabbitTLSKeys {
		if query.Has(key) {
			return fmt.Errorf("transport URL must not set %s in its query: the option is managed via the tls block of "+
				"the messaging spec, and oslo.messaging lets the query override it", key)
		}
	}
	return nil
}

// OwnRabbitTLSKeys sets the three TLS keys of [oslo_messaging_rabbit] in merged to
// what section, the output of RabbitSection, holds, and deletes each one section does
// not hold. A renderer calls it after config.MergeDefaults, which lets extraConfig
// win: a value that admission only carries for a stored object never reaches the file
// this way.
func OwnRabbitTLSKeys(merged map[string]map[string]string, section map[string]string) {
	for _, key := range rabbitTLSKeys {
		value, rendered := section[key]
		if !rendered {
			delete(merged[rabbitSectionName], key)
			continue
		}
		if merged[rabbitSectionName] == nil {
			merged[rabbitSectionName] = map[string]string{}
		}
		merged[rabbitSectionName][key] = value
	}
}
