// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
// MariaDB is not read again while that CA stays the same. A failed check stands for
// databaseGateRequeueAfter.
const engineConnectionRecheck = 10 * time.Minute

// engineConnectionWriteTimeout bounds one write of a CA. OpenBao connects to the MariaDB
// during the write, and a pass writes to one MariaDB after the other. The writes of a pass
// have to end well before databaseGateRequeueAfter, the time the first failure stands for.
const engineConnectionWriteTimeout = 5 * time.Second

// The OpenBao bootstrap scripts the messages of an engine connection name.
const (
	openBaoAuthScript           = "deploy/bases/shared-openbao/bootstrap/setup-auth.sh"
	openBaoPoliciesScript       = "deploy/bases/shared-openbao/bootstrap/setup-policies.sh"
	openBaoDatabaseTenantScript = "deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh"
)

// errEngineConnectionWrite marks a failed write of a CA. OpenBao connects to the MariaDB
// during the write, so the cause may be that MariaDB alone.
var errEngineConnectionWrite = errors.New("writing the CA")

// engineConnectionLog remembers what the last check of every engine connection found,
// so the passes over a ControlPlane call OpenBao at most once per interval of the
// check. It lives in memory: a restart costs one check more.
type engineConnectionLog struct {
	mu     sync.Mutex
	checks map[engineConnectionKey]engineConnectionCheck
}

// engineConnectionKey names a connection, a MariaDB, or with neither of them the
// session of the ControlPlane with OpenBao. All connections of a ControlPlane share its
// session.
type engineConnectionKey struct {
	controlPlane types.UID
	mariadb      types.NamespacedName
	connection   string
}

// engineConnectionCheck is the outcome of one check. Without a problem and an error
// the connection carried ca.
type engineConnectionCheck struct {
	ca      string
	at      time.Time
	problem string
	err     error
}

// interval is how long the outcome stands.
func (c engineConnectionCheck) interval() time.Duration {
	if c.problem != "" || c.err != nil {
		return databaseGateRequeueAfter
	}
	return engineConnectionRecheck
}

// recall returns the last check and the time from now until the next one, which is
// zero when that is due: there is no check, its interval has passed, or it was made
// with another CA.
func (l *engineConnectionLog) recall(key engineConnectionKey, ca string, now time.Time) (engineConnectionCheck, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	check, found := l.checks[key]
	if !found || check.ca != ca {
		return engineConnectionCheck{}, 0
	}
	return check, max(0, check.interval()-now.Sub(check.at))
}

// record notes the outcome of a check, and drops the entries that are due anyway,
// those of deleted ControlPlanes among them.
func (l *engineConnectionLog) record(key engineConnectionKey, check engineConnectionCheck) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.checks == nil {
		l.checks = map[engineConnectionKey]engineConnectionCheck{}
	}
	for other, old := range l.checks {
		if check.at.Sub(old.at) >= old.interval() {
			delete(l.checks, other)
		}
	}
	l.checks[key] = check
}

// engineConnections is what the OpenBao database engine needs before a MariaDB
// may refuse clear text.
type engineConnections struct {
	// problem says why a connection does not carry the CA of the MariaDB yet. It is
	// empty when all of them do, and when the engine has no connection to it.
	problem string
	// recheckIn is the time until a connection has to be checked again. It is zero
	// without a connection.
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
// or a later pass has to resolve is a problem. Until the next check is due, a pass
// reports the outcome of the last one. A login and a read that failed stand for every
// instance of cp, and a write without an answer for every connection of the instance, so
// no pass waits for the timeout once per connection.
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
	report := engineConnections{recheckIn: engineConnectionRecheck}
	problems := make([]string, len(targets))
	var due []int
	for i, target := range targets {
		key := engineConnectionKey{controlPlane: cp.UID, connection: target.engineConnection()}
		check, in := r.engineConnections.recall(key, string(ca), now)
		if in == 0 {
			due = append(due, i)
			continue
		}
		problems[i] = check.problem
		report.recheckIn = min(report.recheckIn, in)
	}
	if len(due) == 0 {
		report.problem = joinNonEmpty("; ", problems...)
		return report, nil
	}

	sessionKey := engineConnectionKey{controlPlane: cp.UID}
	if failed, in := r.engineConnections.recall(sessionKey, "", now); in > 0 {
		return engineConnections{problem: failed.problem, recheckIn: in}, failed.err
	}
	instanceKey := engineConnectionKey{controlPlane: cp.UID, mariadb: instance.NamespacedName}
	if failed, in := r.engineConnections.recall(instanceKey, string(ca), now); in > 0 {
		return engineConnections{recheckIn: in}, failed.err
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
		refused := engineConnectionProblem("OpenBao refuses the login of the operator; run %s: %v", openBaoAuthScript, err)
		r.engineConnections.record(sessionKey, engineConnectionCheck{at: now, problem: refused.problem})
		return refused, nil
	case err != nil:
		err = fmt.Errorf("logging in on OpenBao: %w", err)
		r.engineConnections.record(sessionKey, engineConnectionCheck{at: now, err: err})
		return engineConnections{}, err
	}
	defer closeOpenBao(ctx, bao)

	for _, i := range due {
		connection := targets[i].engineConnection()
		problem, err := ensureEngineConnectionCA(ctx, bao, connection, string(ca))
		switch {
		case errors.Is(err, errEngineConnectionWrite):
			r.engineConnections.record(instanceKey, engineConnectionCheck{ca: string(ca), at: now, err: err})
			return engineConnections{}, err
		case err != nil:
			r.engineConnections.record(sessionKey, engineConnectionCheck{at: now, err: err})
			return engineConnections{}, err
		}
		check := engineConnectionCheck{ca: string(ca), at: now, problem: problem}
		r.engineConnections.record(engineConnectionKey{controlPlane: cp.UID, connection: connection}, check)
		problems[i] = problem
		report.recheckIn = min(report.recheckIn, check.interval())
	}
	report.problem = joinNonEmpty("; ", problems...)
	return report, nil
}

// ensureEngineConnectionCA writes ca into the connection when it carries another
// one, and returns what keeps it from doing so. The error of a write is an
// errEngineConnectionWrite.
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
		writeCtx, cancel := context.WithTimeout(ctx, engineConnectionWriteTimeout)
		defer cancel()
		if err = bao.WriteDatabaseConnectionCA(writeCtx, dbEngineMount, connection, ca); err != nil {
			err = fmt.Errorf("%w: %w", errEngineConnectionWrite, err)
		}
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
