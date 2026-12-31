// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// saveData dumps the schemas of the named services as they are before the import. A
// restore that cannot save them ends, and the services start again.
func (p *databaseRestorePass) saveData(ctx context.Context) (databaseRestoreOutcome, error) {
	if p.restore.Spec.SafetyBackup == c5c3v1alpha1.DatabaseRestoreSafetyBackupSkip {
		return restoreDone(conditionReasonSafetyBackupSkipped, "spec.safetyBackup is Skip, so the current data is not saved"), nil
	}
	targets, hold, err := p.targets(ctx)
	if err != nil || hold != nil {
		return ptr.Deref(hold, databaseRestoreOutcome{}), err
	}
	outcome, err := p.each(targets, conditionReasonSafetyBackupReady, func(target *databaseBackupTarget) (databaseRestoreOutcome, error) {
		return p.saveTarget(ctx, target)
	})
	if err != nil || !outcome.ends {
		return outcome, err
	}
	if err := p.abort(ctx); err != nil {
		return databaseRestoreOutcome{}, err
	}
	return outcome, nil
}

// saveTarget runs the safety dump of one MariaDB. It prunes no older dump.
func (p *databaseRestorePass) saveTarget(ctx context.Context, target *databaseBackupTarget) (databaseRestoreOutcome, error) {
	env, err := databaseDumpEnv(p.cp, target.NamespacedName, databaseDumpReasonSafety, 0, target.services, nil)
	if err != nil {
		return databaseRestoreOutcome{}, err
	}
	dump := databaseSQLContainer(target.mariadb, databaseDumpContainer, databaseDumpScript, databaseServiceHost(target.mariadb), env)
	j, run, err := p.runJob(ctx, target, "safety", string(p.restore.UID), databaseJobSpec(target.Name, databaseJobPod(target.mariadb, nil, dump)))
	if err != nil {
		return databaseRestoreOutcome{}, err
	}
	switch {
	case run.failed != "":
		return restoreEnds(conditionReasonSafetyBackupFailed,
			"MariaDB %s: Job %s failed: %s. No data has changed, and the services start again", target, j.Name, run.failed), nil
	case !run.done:
		return restoreWaits(conditionReasonSafetyBackupRunning, "Job %s saves the current data", j.Name), nil
	}
	// A Job that has succeeded has written its dump, so a restore goes on when the name of
	// it is lost.
	message := "there was no data to save"
	if summary, err := parseDatabaseDumpSummary(run.message); err != nil {
		message = fmt.Sprintf("Job %s has saved the data and did not name the dump: %v", j.Name, err)
	} else if summary.File != "" {
		p.dump(target).SafetyFile = summary.File
		message = "saved in " + summary.File
	}
	return restoreDone(conditionReasonSafetyBackupReady, message), nil
}

// importData replaces the schemas of the named services with those of the dumps. It has
// no deadline and starts from the beginning after a failure, and until it is complete the
// services stay stopped.
func (p *databaseRestorePass) importData(ctx context.Context) (databaseRestoreOutcome, error) {
	targets, hold, err := p.targets(ctx)
	if err != nil || hold != nil {
		return ptr.Deref(hold, databaseRestoreOutcome{}), err
	}
	if p.restore.Status.ImportStartedAt == nil {
		for _, target := range targets {
			if !mariaDBSteady(target.mariadb) {
				return restoreWaits(conditionReasonWaitingForDatabase, "MariaDB %s is not Ready or is being updated", target), nil
			}
		}
		// The mark tells a later restore that the schemas of a service may be half filled.
		// Both the mark and the time are there before the first Job exists: a restore that
		// is deleted after that leaves the services stopped.
		for _, state := range p.named {
			if _, err := p.applyService(ctx, state, true, string(p.restore.UID)); err != nil {
				return databaseRestoreOutcome{reason: conditionReasonImportingData}, err
			}
		}
		p.restore.Status.ImportStartedAt = p.now()
		outcome := restoreWaits(conditionReasonImportingData, "replaces the schemas of %s", p.serviceNames())
		outcome.requeueAfter = commonreconcile.RequeueNextPass
		return outcome, nil
	}
	return p.each(targets, conditionReasonDataImported, func(target *databaseBackupTarget) (databaseRestoreOutcome, error) {
		return p.importTarget(ctx, target)
	})
}

func (p *databaseRestorePass) importTarget(ctx context.Context, target *databaseBackupTarget) (databaseRestoreOutcome, error) {
	failed := databaseRestoreOutcome{reason: conditionReasonImportingData}
	dump := p.dump(target)
	if dump.ImportedAt != nil {
		return restoreDone(conditionReasonDataImported, "imported "+dump.File), nil
	}
	host := databaseNodeHosts(target.mariadb)[0]
	run := databaseSQLContainer(target.mariadb, "import", databaseImportScript, host, databaseImportEnv(target.mariadb, *dump, target.services))
	spec := databaseJobSpec(target.Name, databaseJobPod(target.mariadb, nil, run))
	// The time grows with the data, and an import that is stopped halfway is worth nothing.
	spec.ActiveDeadlineSeconds = nil
	j, job, err := p.runJob(ctx, target, "import", dump.File, spec)
	if err != nil {
		return failed, err
	}
	if job.failed != "" {
		outcome := restoreWaits(conditionReasonImportFailed, "Job %s failed: %s. It runs again, and the services stay stopped",
			j.Name, strings.TrimPrefix(job.failed, conditionReasonImportFailed+": "))
		outcome.requeueAfter = job.requeueAfter
		return outcome, nil
	}
	if !job.done {
		return restoreWaits(conditionReasonImportingData, "Job %s imports %s", j.Name, dump.File), nil
	}
	for _, state := range target.services {
		i := slices.IndexFunc(dump.Releases, func(r c5c3v1alpha1.DatabaseRestoreRelease) bool { return string(r.Service) == state.service })
		if i < 0 {
			return failed, fmt.Errorf("status.dumps names no release of service %s", state.service)
		}
		if err := p.recordRestoredRelease(ctx, state, dump.Releases[i].Release); err != nil {
			return failed, err
		}
	}
	if err := p.renewDatabaseAccess(ctx, target); err != nil {
		return failed, err
	}
	// The time is in the status before the services get new credentials, which have to be
	// younger.
	dump.ImportedAt = p.now()
	outcome := restoreWaits(conditionReasonImportingData, "imported %s", dump.File)
	outcome.requeueAfter = commonreconcile.RequeueNextPass
	return outcome, nil
}

// renewDatabaseAccess makes the mariadb-operator look at the Database, User and Grant
// resources of target again. It does so by itself every ten hours alone, and a MariaDB
// that was rebuilt empty has none of what they describe.
func (p *databaseRestorePass) renewDatabaseAccess(ctx context.Context, target *databaseBackupTarget) error {
	databases, users, grants := &mariadbv1alpha1.DatabaseList{}, &mariadbv1alpha1.UserList{}, &mariadbv1alpha1.GrantList{}
	for _, list := range []client.ObjectList{databases, users, grants} {
		if err := target.reads.List(ctx, list, client.InNamespace(target.Namespace)); err != nil {
			return fmt.Errorf("listing the resources of MariaDB %s: %w", target, err)
		}
	}
	var stale []client.Object
	add := func(obj client.Object, mariadb string) {
		if mariadb == target.Name && obj.GetAnnotations()[databaseRestoreMark] != string(p.restore.UID) {
			stale = append(stale, obj)
		}
	}
	for i := range databases.Items {
		add(&databases.Items[i], databases.Items[i].Spec.MariaDBRef.Name)
	}
	for i := range users.Items {
		add(&users.Items[i], users.Items[i].Spec.MariaDBRef.Name)
	}
	for i := range grants.Items {
		add(&grants.Items[i], grants.Items[i].Spec.MariaDBRef.Name)
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{databaseRestoreMark: string(p.restore.UID)},
	}})
	if err != nil {
		return fmt.Errorf("encoding the annotation %s: %w", databaseRestoreMark, err)
	}
	for _, obj := range stale {
		if err := target.c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("annotating %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
		}
	}
	return nil
}

// refreshCredentials asks for new database credentials of the named services and waits
// until they have arrived. The user of the ones they have is gone with a MariaDB that was
// rebuilt. In credentialsMode Static there is nothing to ask for.
func (p *databaseRestorePass) refreshCredentials(ctx context.Context) (*databaseRestoreOutcome, error) {
	var importedAt time.Time
	for _, dump := range p.restore.Status.Dumps {
		if dump.ImportedAt != nil && dump.ImportedAt.After(importedAt) {
			importedAt = dump.ImportedAt.Time
		}
	}
	var missing []string
	for _, consumer := range databaseConsumers(p.cp) {
		if !slices.ContainsFunc(p.named, func(state databaseServiceState) bool { return state.service == consumer.service }) {
			continue
		}
		c, hold := p.cluster(ctx, consumer.namespace)
		if hold != nil {
			return hold, nil
		}
		for _, credential := range consumer.credentials {
			key := types.NamespacedName{Namespace: credential.namespace, Name: credential.secretName}
			if err := resyncExternalSecret(ctx, c, key.Namespace, key.Name, string(p.restore.UID)); err != nil {
				return nil, err
			}
			secret := &esov1.ExternalSecret{}
			if err := c.Get(ctx, key, secret); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("reading ExternalSecret %s: %w", key, err)
			} else if apierrors.IsNotFound(err) || secret.Status.RefreshTime.Time.Before(importedAt) {
				missing = append(missing, "ExternalSecret "+key.String())
			}
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	outcome := restoreWaits(conditionReasonWaitingForDatabaseCredentials,
		"no new credentials since the import: %s", strings.Join(missing, ", "))
	return &outcome, nil
}
