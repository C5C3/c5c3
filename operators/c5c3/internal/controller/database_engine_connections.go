// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/openbao"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// engineConnectionRecheck is how long a connection that carries the CA of its
// MariaDB is not read again while that CA stays the same.
const engineConnectionRecheck = 10 * time.Minute

// The OpenBao bootstrap scripts the messages of an engine connection name.
const (
	openBaoAuthScript           = "deploy/bases/shared-openbao/bootstrap/setup-auth.sh"
	openBaoPoliciesScript       = "deploy/bases/shared-openbao/bootstrap/setup-policies.sh"
	openBaoDatabaseTenantScript = "deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh"
)

// engineConnectionLog remembers which engine connections carry the CA of their
// MariaDB, so a converged ControlPlane reads each at most once per
// engineConnectionRecheck. It lives in memory: a restart costs one read more.
type engineConnectionLog struct {
	mu       sync.Mutex
	verified map[engineConnectionKey]engineConnectionCheck
}

type engineConnectionKey struct {
	controlPlane types.UID
	connection   string
}

type engineConnectionCheck struct {
	ca string
	at time.Time
}

// recheckIn returns the time from now until the connection has to be read again,
// and zero when that is due: it was not read within engineConnectionRecheck, or
// carried another CA then.
func (l *engineConnectionLog) recheckIn(key engineConnectionKey, ca string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	check, found := l.verified[key]
	if !found || check.ca != ca {
		return 0
	}
	return max(0, engineConnectionRecheck-now.Sub(check.at))
}

// record notes that the connection carries ca at now, and drops the entries that
// are due anyway, those of deleted ControlPlanes among them.
func (l *engineConnectionLog) record(key engineConnectionKey, ca string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.verified == nil {
		l.verified = map[engineConnectionKey]engineConnectionCheck{}
	}
	for other, check := range l.verified {
		if now.Sub(check.at) >= engineConnectionRecheck {
			delete(l.verified, other)
		}
	}
	l.verified[key] = engineConnectionCheck{ca: ca, at: now}
}

// engineConnections is what the OpenBao database engine needs before a MariaDB
// may refuse clear text.
type engineConnections struct {
	// problem says why a connection does not carry the CA of the MariaDB yet. It is
	// empty when all of them do, and when the engine has no connection to it.
	problem string
	// recheckIn is the time until a connection without a problem has to be read
	// again. It is zero without a connection.
	recheckIn time.Duration
}

func engineConnectionProblem(format string, args ...any) engineConnections {
	return engineConnections{problem: fmt.Sprintf(format, args...)}
}

// reconcileEngineConnections writes the CA of mariadb, a Ready instance that
// serves TLS, into every connection the OpenBao database engine has to it. c is
// the client of the instance's namespace.
//
// OpenBao opens a connection with the new CA before it stores it, so a CA that
// does not verify the server changes nothing. The connections themselves are
// created by setup-database-tenant.sh. The operator's policy lets it set the CA
// of one that exists, and nothing else.
//
// An error means that OpenBao or the API server did not answer. Everything a human
// or a later pass has to resolve is a problem.
func (r *ControlPlaneReconciler) reconcileEngineConnections(
	ctx context.Context, c client.Client, cp *c5c3v1alpha1.ControlPlane,
	instance *databaseInstance, mariadb *mariadbv1alpha1.MariaDB,
) (engineConnections, error) {
	targets := instance.credentials()
	if len(targets) == 0 {
		return engineConnections{}, nil
	}
	ca, err := readSecretKey(ctx, c, client.ObjectKey{
		Namespace: instance.Namespace, Name: mariadb.TLSCABundleSecretKeyRef().Name,
	}, database.TLSCAFileName)
	if err != nil {
		return engineConnections{}, err
	}
	if len(ca) == 0 {
		return engineConnectionProblem("Secret %s/%s has no %s yet, the CA the OpenBao database engine verifies the MariaDB with",
			instance.Namespace, mariadb.TLSCABundleSecretKeyRef().Name, database.TLSCAFileName), nil
	}

	now := orderClockNow(r.Now)
	recheckIn := engineConnectionRecheck
	var due []string
	for _, target := range targets {
		connection := target.engineConnection()
		if in := r.engineConnections.recheckIn(engineConnectionKey{cp.UID, connection}, string(ca), now); in > 0 {
			recheckIn = min(recheckIn, in)
			continue
		}
		due = append(due, connection)
	}
	if len(due) == 0 {
		return engineConnections{recheckIn: recheckIn}, nil
	}

	certificate, err := r.issuedClientCertificate(ctx, c, targets)
	if err != nil {
		return engineConnections{}, err
	}
	if certificate == nil {
		return engineConnectionProblem("waiting for cert-manager to issue a client certificate for OpenBao into Secret %s/%s",
			targets[0].namespace, targets[0].certName), nil
	}
	bao, err := r.OpenBao.login(ctx, r.Client, cp.Namespace, effectiveControlPlaneStoreRef(cp), certificate)
	switch {
	case openbao.IsPermissionDenied(err):
		return engineConnectionProblem("OpenBao refuses the login of the operator; run %s: %v", openBaoAuthScript, err), nil
	case err != nil:
		return engineConnections{}, fmt.Errorf("logging in on OpenBao: %w", err)
	}
	defer closeOpenBao(ctx, bao)

	var problems []string
	for _, connection := range due {
		problem, err := ensureEngineConnectionCA(ctx, bao, connection, string(ca))
		if err != nil {
			return engineConnections{}, err
		}
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		r.engineConnections.record(engineConnectionKey{cp.UID, connection}, string(ca), now)
	}
	return engineConnections{problem: strings.Join(problems, "; "), recheckIn: recheckIn}, nil
}

// ensureEngineConnectionCA writes ca into the connection when it carries another
// one, and returns what keeps it from doing so.
func ensureEngineConnectionCA(ctx context.Context, bao openbao.Client, connection, ca string) (string, error) {
	name := dbEngineMount + "/config/" + connection
	live, found, err := bao.ReadDatabaseConnection(ctx, dbEngineMount, connection)
	if err == nil && !found {
		return fmt.Sprintf("the OpenBao connection %s does not exist; run %s", name, openBaoDatabaseTenantScript), nil
	}
	if err == nil {
		if live.CACert == ca {
			return "", nil
		}
		err = bao.WriteDatabaseConnectionCA(ctx, dbEngineMount, connection, ca)
	}

	var answer *openbao.APIError
	switch {
	case err == nil:
		return "", nil
	case openbao.IsPermissionDenied(err):
		return fmt.Sprintf("the OpenBao policy of the operator does not admit the connection %s; run %s: %v",
			name, openBaoPoliciesScript, err), nil
	case errors.As(err, &answer) && answer.StatusCode < http.StatusInternalServerError:
		return fmt.Sprintf("OpenBao did not take the CA of the MariaDB for the connection %s: %v", name, err), nil
	default:
		return "", fmt.Errorf("checking the OpenBao connection %s: %w", name, err)
	}
}

// issuedClientCertificate returns the first issued Secret among the client
// certificates of targets, and nil while there is none. Each of them carries a
// key pair the OpenBao listener accepts.
func (r *ControlPlaneReconciler) issuedClientCertificate(
	ctx context.Context, c client.Client, targets []dbCredentialTarget,
) (*corev1.Secret, error) {
	for _, target := range targets {
		key := client.ObjectKey{Namespace: target.namespace, Name: target.certName}
		secret := &corev1.Secret{}
		switch err := c.Get(ctx, key, secret); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("reading the OpenBao client certificate %s: %w", key, err)
		case openBaoClientCertIssued(secret):
			return secret, nil
		}
	}
	return nil, nil
}

// readSecretKey returns the value of dataKey in the Secret key, and nil when
// either is missing.
func readSecretKey(ctx context.Context, c client.Reader, key client.ObjectKey, dataKey string) ([]byte, error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading Secret %s: %w", key, err)
	}
	return secret.Data[dataKey], nil
}
