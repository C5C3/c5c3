// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/openbao"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// openBaoOperatorAuthRole is the Kubernetes-auth role the operator logs in
	// with (setup-auth.sh, the c5c3-operator role).
	openBaoOperatorAuthRole = "c5c3-operator"
	// operatorServiceAccountTokenPath is where the kubelet projects the
	// operator's own ServiceAccount token.
	operatorServiceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101 false positive: a file path, not a credential.
)

// OpenBaoLogin logs the operator in on OpenBao under its own identity. The zero
// value is what the operator runs with; the fields are seams for the tests.
type OpenBaoLogin struct {
	// Dial opens the session; nil means openbao.Login.
	Dial func(context.Context, openbao.Config) (openbao.Client, error)
	// ServiceAccountToken returns the token the operator logs in with; nil reads
	// operatorServiceAccountTokenPath on every call, because the kubelet rotates
	// the projected token in place.
	ServiceAccountToken func() (string, error)
}

// login opens a session with the operator's ServiceAccount token and the client
// keypair certSecret carries. The server and the Kubernetes-auth mount come from
// storeRef, a namespaced store resolved in namespace through c, the way the
// generators' connection does. The caller closes the session (closeOpenBao).
func (l OpenBaoLogin) login(
	ctx context.Context, c client.Client, namespace string, storeRef commonv1.SecretStoreRefSpec, certSecret *corev1.Secret,
) (openbao.Client, error) {
	jwt, err := l.token()
	if err != nil {
		return nil, fmt.Errorf("reading the operator's ServiceAccount token: %w", err)
	}
	dial := l.Dial
	if dial == nil {
		dial = openbao.Login
	}
	server, mount := openBaoConnectionFor(ctx, c, namespace, storeRef)
	return dial(ctx, openbao.Config{
		Server:          server,
		KubernetesMount: mount,
		Role:            openBaoOperatorAuthRole,
		JWT:             jwt,
		CACert:          certSecret.Data[database.TLSCAFileName],
		ClientCert:      certSecret.Data[database.TLSCertFileName],
		ClientKey:       certSecret.Data[database.TLSKeyFileName],
	})
}

func (l OpenBaoLogin) token() (string, error) {
	if l.ServiceAccountToken != nil {
		return l.ServiceAccountToken()
	}
	token, err := os.ReadFile(operatorServiceAccountTokenPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(token)), nil
}

// closeOpenBao revokes the session's token. A failure is logged and dropped:
// the token expires within the c5c3-operator role's 15 minutes anyway.
func closeOpenBao(ctx context.Context, bao openbao.Client) {
	if err := bao.Close(ctx); err != nil {
		log.FromContext(ctx).V(1).Info("revoking the operator's OpenBao token failed", "error", err.Error())
	}
}

// openBaoClientCertIssued reports whether the client-certificate Secret carries
// the keypair and the CA a login needs.
func openBaoClientCertIssued(secret *corev1.Secret) bool {
	for _, key := range []string{database.TLSCertFileName, database.TLSKeyFileName, database.TLSCAFileName} {
		if len(secret.Data[key]) == 0 {
			return false
		}
	}
	return true
}
