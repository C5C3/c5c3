// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The reasons of DatabaseTLSReady.
const (
	conditionReasonNoManagedDatabase              = "NoManagedDatabase"
	conditionReasonWaitingForCertificateAuthority = "WaitingForCertificateAuthority"
	conditionReasonWaitingForDatabase             = "WaitingForDatabase"
	conditionReasonWaitingForEngineConnection     = "WaitingForEngineConnection"
	conditionReasonEngineConnectionsVerified      = "EngineConnectionsVerified"
	conditionReasonDatabaseTLSError               = "DatabaseTLSError"
)

// mariaDBServesTLS reports whether m offers TLS. The mariadb-operator writes
// enabled: true into an unset spec.tls.
func mariaDBServesTLS(m *mariadbv1alpha1.MariaDB) bool {
	return m.Spec.TLS == nil || m.Spec.TLS.Enabled
}

// reconcileDatabaseTLS drives DatabaseTLSReady: it writes the CA of every MariaDB
// the services of cp connect to into the connections the OpenBao database engine
// has to it. Without a managed database it makes no call.
//
// Nothing happens while CertificateAuthorityReady is not True for the current
// generation. The step runs on every pass, also when the pipeline before it ended
// early, so it takes no other condition for granted.
func (r *ControlPlaneReconciler) reconcileDatabaseTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane,
) (ctrl.Result, error) {
	instances := managedDatabaseInstances(cp)
	succeed := func(reason, message string) {
		setTruncatedCondition(&cp.Status.Conditions, cp.Generation, conditionTypeDatabaseTLSReady,
			metav1.ConditionTrue, reason, message)
	}
	fail := conditionFailer(cp, conditionTypeDatabaseTLSReady)
	if len(instances) == 0 {
		succeed(conditionReasonNoManagedDatabase, "the ControlPlane has no managed database")
		return ctrl.Result{}, nil
	}
	if !conditions.IsTrueAt(cp.Status.Conditions, conditionTypeCertificateAuthorityReady, cp.Generation) {
		fail(conditionReasonWaitingForCertificateAuthority,
			"waiting for the certificate authority of the ControlPlane (CertificateAuthorityReady)")
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	var (
		result   ctrl.Result
		waiting  string // the reason of the first instance that is not there yet
		messages []string
		errs     []error
	)
	for _, instance := range instances {
		report, err := r.reconcileInstanceTLS(ctx, cp, instance)
		if err != nil {
			report = databaseTLSReport{waiting: conditionReasonDatabaseTLSError, message: err.Error()}
			errs = append(errs, fmt.Errorf("MariaDB %s: %w", instance, err))
		}
		waiting = cmp.Or(waiting, report.waiting)
		messages = append(messages, fmt.Sprintf("MariaDB %s: %s", instance, report.message))
		result = commonreconcile.ShortestRequeue(result, ctrl.Result{RequeueAfter: report.requeueAfter})
	}

	message := strings.Join(messages, "; ")
	if waiting != "" {
		fail(waiting, message)
		return result, errors.Join(errs...)
	}
	succeed(conditionReasonEngineConnectionsVerified, message)
	return result, nil
}

// databaseTLSReport is what the step found on one instance.
type databaseTLSReport struct {
	// waiting is the reason the instance holds DatabaseTLSReady back, and empty
	// when it does not.
	waiting string
	message string
	// requeueAfter is the time until the step has to look at the instance again
	// without an event, and zero when it does not.
	requeueAfter time.Duration
}

// reconcileInstanceTLS runs the step for one instance.
func (r *ControlPlaneReconciler) reconcileInstanceTLS(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, instance *databaseInstance,
) (databaseTLSReport, error) {
	wait := func(reason, message string) databaseTLSReport {
		return databaseTLSReport{waiting: reason, message: message, requeueAfter: infraRequeueAfter}
	}
	c, err := r.childrenClientFor(ctx, cp, instance.Namespace)
	if err != nil {
		return wait(commonmulticluster.TargetClusterUnavailable, err.Error()), nil
	}
	mariadb := &mariadbv1alpha1.MariaDB{}
	switch err := c.Get(ctx, instance.NamespacedName, mariadb); {
	case apierrors.IsNotFound(err):
		return wait(conditionReasonWaitingForDatabase, "does not exist yet"), nil
	case err != nil:
		return databaseTLSReport{}, fmt.Errorf("reading the resource: %w", err)
	case !conditions.IsReady(mariadb.Status.Conditions):
		return wait(conditionReasonWaitingForDatabase, "is not Ready"), nil
	case !mariaDBServesTLS(mariadb):
		return databaseTLSReport{message: "serves no TLS"}, nil
	}

	engine, err := r.reconcileEngineConnections(ctx, c, cp, instance, mariadb)
	switch {
	case err != nil:
		return databaseTLSReport{}, err
	case engine.problem != "":
		return wait(conditionReasonWaitingForEngineConnection, engine.problem), nil
	case engine.recheckIn == 0:
		return databaseTLSReport{message: "no OpenBao connection uses it"}, nil
	}
	return databaseTLSReport{message: "its OpenBao connections verify it", requeueAfter: engine.recheckIn}, nil
}
