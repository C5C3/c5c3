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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/release"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// verifyDump checks the dump of one MariaDB and records it in status.dumps. A MariaDB
// without a backup volume has no dump, unless the bucket has one: then the volume is
// created for it.
func (p *databaseRestorePass) verifyDump(ctx context.Context, target *databaseBackupTarget) (databaseRestoreOutcome, error) {
	var none databaseRestoreOutcome
	live, problem, err := p.plane.databaseBackupObjectsOf(ctx, p.cp, target)
	if err != nil {
		return none, err
	}
	if problem != nil {
		return restoreEnds(conditionReasonDumpNotFound, "MariaDB %s: %s", target, problem.message), nil
	}
	claim := live.claim
	if claim == nil {
		if target.settings.S3 == nil {
			return restoreEnds(conditionReasonDumpNotFound, "MariaDB %s has no backup volume %s",
				target, databaseBackupClaimName(target.Name)), nil
		}
		if claim, problem, err = p.plane.ensureDatabaseBackupClaim(ctx, target); err != nil {
			return none, err
		}
	}
	if problem == nil {
		if problem, err = p.plane.ensureDatabaseBackupCredentials(ctx, p.cp, target); err != nil {
			return none, err
		}
	}
	if problem != nil {
		outcome := restoreWaits(conditionReasonDumpReadFailed, "%s", problem.message)
		outcome.requeueAfter = problem.requeueAfter
		return outcome, nil
	}

	dump := p.dump(target)
	env := []corev1.EnvVar{
		{Name: "TARGET_STAMP", Value: p.restore.Spec.TargetTime.UTC().Format(databaseDumpTimeLayout)},
		// A dump that was verified once is the only one the restore may work on.
		{Name: "DUMP_FILE", Value: dump.File},
	}
	var fetch []corev1.Container
	if s3 := target.settings.S3; s3 != nil {
		fetch = append(fetch, databaseShifterContainer(p.cp, target.NamespacedName, s3, "fetch", databaseFetchScript, env...))
	}
	pod := databaseJobPod(target.mariadb, fetch, databaseVolumeContainer(target.mariadb, "verify", databaseVerifyScript, env))
	rerunKey, err := p.verifyRerunKey(ctx, target)
	if err != nil {
		return none, err
	}
	j, run, err := p.runJob(ctx, target, "verify", rerunKey, databaseJobSpec(target.Name, pod))
	if err != nil {
		return none, err
	}
	var found databaseVerifySummary
	if run.done {
		if err := json.Unmarshal([]byte(run.message), &found); err != nil {
			if run, err = run.fail(ctx, target.c, "it did not say which dump it read", databaseRestoreRetryDelay); err != nil {
				return none, err
			}
		}
	}
	if run.failed != "" {
		for _, reason := range []string{conditionReasonDumpNotFound, conditionReasonDumpCorrupt} {
			if message, ended := strings.CutPrefix(run.failed, reason+": "); ended {
				return restoreEnds(reason, "MariaDB %s: %s", target, message), nil
			}
		}
		outcome := restoreWaits(conditionReasonDumpReadFailed, "Job %s failed: %s",
			j.Name, strings.TrimPrefix(run.failed, conditionReasonDumpReadFailed+": "))
		outcome.requeueAfter = run.requeueAfter
		return outcome, nil
	}
	if !run.done {
		message := fmt.Sprintf("Job %s reads the dump", j.Name)
		if claim.Status.Phase != corev1.ClaimBound {
			message += fmt.Sprintf("; PersistentVolumeClaim %s is not bound yet", claim.Name)
		}
		return restoreWaits(conditionReasonVerifyingDumps, "%s", message), nil
	}
	return p.recordDump(target, dump, found), nil
}

// verifyRerunKey is the key under which the dump of target is checked. The retention can
// delete the dump between the check in mode Verify and the restore, so a change of the mode
// checks it again. In mode Restore the key also names the newest other Job on the volume and
// how it ended: one that still runs can delete the file after the check, so its end checks
// the file again. The Jobs of a DatabaseRestore delete no dump and are left out. One that
// fails every minute would otherwise repeat the check for as long as it does.
func (p *databaseRestorePass) verifyRerunKey(ctx context.Context, target *databaseBackupTarget) (string, error) {
	key := string(p.restore.Spec.Mode)
	if p.restore.Spec.Mode != c5c3v1alpha1.DatabaseRestoreModeRestore {
		return key, nil
	}
	jobs, err := listDatabaseJobs(ctx, target.reads, target.NamespacedName)
	if err != nil {
		return "", err
	}
	var last metav1.Time
	for i := range jobs {
		if jobs[i].Labels[databaseRestoreMark] != "" {
			continue
		}
		if ended := finishedDatabaseJobAt(&jobs[i]); last.Before(&ended) {
			last, key = ended, fmt.Sprintf("%s@%s@%s", p.restore.Spec.Mode, jobs[i].UID, job.TerminalCondition(&jobs[i]))
		}
	}
	return key, nil
}

// dump returns the entry of status.dumps for target, and adds one when there is none.
func (p *databaseRestorePass) dump(target *databaseBackupTarget) *c5c3v1alpha1.DatabaseRestoreDumpStatus {
	dumps := &p.restore.Status.Dumps
	i := slices.IndexFunc(*dumps, func(d c5c3v1alpha1.DatabaseRestoreDumpStatus) bool {
		return d.Namespace == target.Namespace && d.Name == target.Name
	})
	if i < 0 {
		i = len(*dumps)
		*dumps = append(*dumps, c5c3v1alpha1.DatabaseRestoreDumpStatus{Namespace: target.Namespace, Name: target.Name})
	}
	return &(*dumps)[i]
}

// recordDump compares the header of a complete dump with the services it has to fit, and
// records it.
func (p *databaseRestorePass) recordDump(
	target *databaseBackupTarget, dump *c5c3v1alpha1.DatabaseRestoreDumpStatus, found databaseVerifySummary,
) databaseRestoreOutcome {
	var upgrades []string
	releases := make([]c5c3v1alpha1.DatabaseRestoreRelease, 0, len(target.services))
	for _, state := range target.services {
		dumped, listed := found.Header.Services[state.service]
		for _, schema := range state.schemas {
			listed = listed && slices.Contains(dumped.Schemas, schema)
		}
		if !listed {
			return restoreEnds(conditionReasonServiceNotInDump,
				"dump %s of MariaDB %s does not hold service %s with its schemas %s; choose another targetTime",
				found.File, target, state.service, strings.Join(state.schemas, ", "))
		}
		if dumped.Target != "" {
			return restoreEnds(conditionReasonDumpMidUpgrade,
				"dump %s of MariaDB %s was taken while service %s was upgraded from %s to %s; choose a targetTime before that upgrade",
				found.File, target, state.service, dumped.Release, dumped.Target)
		}
		if problem := dumpReleaseProblem(dumped.Release, state.projected); problem != "" {
			return restoreEnds(conditionReasonDumpReleaseMismatch,
				"service %s has release %s in dump %s of MariaDB %s, which is %s the ControlPlane asks for (%s)",
				state.service, dumped.Release, found.File, target, problem, state.projected)
		}
		if releaseOlder(dumped.Release, state.projected) {
			upgrades = append(upgrades, fmt.Sprintf("%s from %s to %s", state.service, dumped.Release, state.projected))
		}
		releases = append(releases, c5c3v1alpha1.DatabaseRestoreRelease{
			Service: c5c3v1alpha1.DatabaseServiceName(state.service), Release: dumped.Release,
		})
	}
	taken, _ := databaseDumpTime(found.File)
	dump.File, dump.SizeBytes, dump.Releases = found.File, found.SizeBytes, releases
	dump.TakenAt = &metav1.Time{Time: taken}
	message := fmt.Sprintf("dump %s is complete", found.File)
	if len(upgrades) > 0 {
		message += ". The normal upgrade runs again after the restore: " + strings.Join(upgrades, ", ")
	}
	return restoreDone(conditionReasonRestoreDumpsVerified, message)
}

// dumpReleaseProblem says why a service cannot run on a dump of release dumped while the
// ControlPlane asks for projected, and is empty when it can. An upgrade covers one
// release. A release that does not parse, as the empty one of an image without a tag, is
// not compared.
func dumpReleaseProblem(dumped, projected string) string {
	from, err := release.ParseRelease(dumped)
	if err != nil {
		return ""
	}
	to, err := release.ParseRelease(projected)
	switch {
	case err != nil:
		return ""
	case release.IsDowngrade(from, to):
		return "newer than the release"
	case release.IsDowngrade(to, from) && !release.IsSequentialUpgrade(from, to):
		return "more than one release older than the release"
	default:
		return ""
	}
}

// returnsEveryUpgrade ends a restore that is about to stop its services for a return to an
// older release and does not name every service that is still upgrading to a newer one. Its
// import would end the upgrades of the named services alone, so no service would get the
// older release (returnAwaitsRestore) and the stopped ones would wait for it.
func (p *databaseRestorePass) returnsEveryUpgrade(ctx context.Context) (*databaseRestoreOutcome, error) {
	left := newerUpgrades(slices.DeleteFunc(slices.Clone(p.services), p.names))
	if len(left) == 0 {
		return nil, nil
	}
	_, returning, err := p.plane.returningDatabaseRestore(ctx, p.cp)
	if err != nil || !returning {
		return nil, err
	}
	outcome := restoreEnds(conditionReasonUpgradingServiceNotNamed,
		"the ControlPlane returns to release %s, and this restore does not name every service that is still upgrading: %s; "+
			"create another one that does", p.cp.Spec.OpenStackRelease, strings.Join(left, ", "))
	return &outcome, nil
}

// returnRelease is the value of status.returnRelease in mode Verify. It stays once the
// ControlPlane was lowered to it, until no service is newer any more. Then the return is
// complete, and a later upgrade is not part of it.
func (p *databaseRestorePass) returnRelease() string {
	recorded := p.restore.Status.ReturnRelease
	if recorded == p.cp.Spec.OpenStackRelease &&
		slices.ContainsFunc(p.services, func(state databaseServiceState) bool { return state.newerThan(recorded) }) {
		return recorded
	}
	return computeReturnRelease(p.cp, p.services, p.restore.Status.Dumps, p.restore.Spec.Services)
}

// computeReturnRelease returns the older release the ControlPlane can go back to with a
// restore of the named services, and "" when there is none. All of these have to hold:
//
//   - The dumps hold every named service at one and the same release. Patch releases of it
//     count as that release.
//   - That release is older than the one of the ControlPlane.
//   - Every service with a database that has a newer release, asks for one or upgrades to
//     one is named. The schema of any other would be newer than its code. A service with
//     a host database cannot be named.
func computeReturnRelease(
	cp *c5c3v1alpha1.ControlPlane, services []databaseServiceState,
	dumps []c5c3v1alpha1.DatabaseRestoreDumpStatus, named []c5c3v1alpha1.DatabaseServiceName,
) string {
	dumped := map[c5c3v1alpha1.DatabaseServiceName]string{}
	for _, dump := range dumps {
		for _, entry := range dump.Releases {
			parsed, err := release.ParseRelease(entry.Release)
			if err != nil {
				return ""
			}
			dumped[entry.Service] = fmt.Sprintf("%d.%d", parsed.Year, parsed.Minor)
		}
	}
	common := ""
	for _, service := range named {
		switch found := dumped[service]; {
		case found == "" || (common != "" && found != common):
			return ""
		default:
			common = found
		}
	}
	if !releaseOlder(common, cp.Spec.OpenStackRelease) {
		return ""
	}
	for _, state := range services {
		if state.newerThan(common) && !slices.Contains(named, c5c3v1alpha1.DatabaseServiceName(state.service)) {
			return ""
		}
	}
	return common
}

// newerThan reports whether the service has a newer release than the given one, asks for one
// or upgrades to one.
func (s databaseServiceState) newerThan(older string) bool {
	return releaseOlder(older, s.installed) || releaseOlder(older, s.asked) || releaseOlder(older, s.target)
}
