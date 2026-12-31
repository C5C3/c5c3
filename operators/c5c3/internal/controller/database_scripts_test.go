// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// databaseScriptStub stands in for the clients of the backup scripts as shell
// functions, beside databaseDumpStub. The MariaDB is the directory $STUB/db with one
// directory per schema and one file per table, which mariadb-dump prints and the client of
// an import writes. A call without MYSQL_PWD fails, and every call appends its arguments to
// $STUB/argv.
//
//   - sessions-HOST lists the sessions of a node, and unreachable-HOST makes it refuse a
//     connection. import-dies and import-fails name the table after which an import is
//     killed, and after which its client fails.
//   - The bucket is the directory $STUB/bucket. rclone fails with the text of
//     bucket.fail while that file exists.
const databaseScriptStub = `
mariadb() {
  printf 'mariadb %s\n' "$*" >>"$STUB/argv"
  [ -n "${MYSQL_PWD:-}" ] || return 9
  local host='' sql='' one='' schema
  while [ $# -gt 0 ]; do
    case $1 in
      -h) host=$2; shift 2 ;;
      -e) sql=$2; shift 2 ;;
      --one-database) one=$2; shift 2 ;;
      *) shift ;;
    esac
  done
  case $sql in
    'SELECT s.SCHEMA_NAME, COUNT(t.TABLE_NAME)'*)
      for schema in "$STUB"/db/*/; do
        schema=${schema%/}
        printf '%s\t%s\n' "${schema##*/}" "$(ls "$schema" | wc -l | tr -d ' ')"
      done
      ;;
    *) stub_import "$host" "$one" "$sql" ;;
  esac
}

# stub_import HOST ONE SQL answers the calls of an import.
stub_import() {
  local schema current='' kind name rows
  case $3 in
    'SELECT DISTINCT CONCAT(USER'*)
      if [ -f "$STUB/unreachable-$1" ]; then
        echo "ERROR 2002 (HY000): Can't connect to server on '$1' (115)" >&2
        return 1
      fi
      if [ -f "$STUB/sessions-$1" ]; then
        printf '%s\n' "$3" >"$STUB/asked"
        cat "$STUB/sessions-$1"
      fi
      ;;
    'SET SESSION foreign_key_checks=0; CREATE OR REPLACE DATABASE '*)
      schema=${3#*DATABASE $bt}
      schema=${schema%%$bt*}
      rm -rf "${STUB:?}/db/${schema:?}"
      mkdir "$STUB/db/$schema"
      printf '%s\n' "$3" >>"$STUB/created"
      ;;
    '')
      while read -r kind name rows; do
        case $kind in
          USE) current=${name#$bt} current=${current%$bt;} ;;
          TABLE)
            if [ "$current" = "$2" ]; then
              printf '%s' "$rows" >"$STUB/db/$2/$name"
              if [ "$(cat "$STUB/import-dies" 2>/dev/null)" = "$name" ]; then
                kill -KILL $$
              fi
              if [ "$(cat "$STUB/import-fails" 2>/dev/null)" = "$name" ]; then
                echo "ERROR 1114 (HY000) at line 40: The table '$name' is full" >&2
                return 1
              fi
            fi
            ;;
        esac
      done
      ;;
    *)
      echo "stub: unexpected call for $1: $3" >&2
      return 8
      ;;
  esac
}

rclone() {
  printf 'rclone %s\n' "$*" >>"$STUB/argv"
  if [ -f "$STUB/bucket.fail" ]; then
    cat "$STUB/bucket.fail" >&2
    return 1
  fi
  case "$1 $3" in
    'copy '*[!/] | 'lsf '*[!/])
      echo "stub: a request that fails makes $3 a file" >&2
      return 9
      ;;
  esac
  case $1 in
    copy)
      mkdir -p "$STUB/bucket/${3#:s3:}"
      cp "$2"/*.sql.gz "$STUB/bucket/${3#:s3:}/"
      ;;
    lsf) ls "$STUB/bucket/${3#:s3:}" ;;
    copyto)
      if [ -f "$STUB/download.fail" ]; then
        echo partial >"$4"
        cat "$STUB/download.fail" >&2
        return 1
      fi
      cp "$STUB/bucket/${3#:s3:}" "$4"
      ;;
    *) return 9 ;;
  esac
}
`

// databaseDumpStub is mariadb-dump. It is a file in $STUB/bin, because the script runs the
// client through timeout.
//
//   - dump-exit is its exit code after its first schema, and dump-truncated makes it end
//     with 0 before its last line. dump-exit-of and dump-truncated-of name a schema whose
//     dump alone ends like that.
//   - dump-hangs-of names a schema whose dump waits for a lock and does not end.
const databaseDumpStub = `#!/usr/bin/env bash
printf 'mariadb-dump %s\n' "$*" >>"$STUB/argv"
[ -n "${MYSQL_PWD:-}" ] || exit 9
while [ "$1" != --databases ]; do shift; done
shift
printf '/*M!999999\\- enable the sandbox mode */ \n-- MariaDB dump 10.20-12.3.3-MariaDB\n'
for schema in "$@"; do
  printf 'CREATE DATABASE /*!32312 IF NOT EXISTS*/ \x60%s\x60 /*!40100 DEFAULT CHARACTER SET utf8mb3 COLLATE utf8mb3_general_ci */;\n\n' "$schema"
  printf 'USE \x60%s\x60;\n' "$schema"
  for table in "$STUB/db/$schema"/*; do
    if [ -f "$table" ]; then
      printf 'TABLE %s %s\n' "${table##*/}" "$(cat "$table")"
    fi
  done
  if [ -f "$STUB/dump-exit" ]; then
    echo "mariadb-dump: Got error: 2013: Lost connection to server during query" >&2
    exit "$(cat "$STUB/dump-exit")"
  fi
  if [ "$(cat "$STUB/dump-exit-of" 2>/dev/null)" = "$schema" ]; then
    echo "mariadb-dump: Couldn't execute 'SHOW FIELDS FROM v': View 'broken.v' references invalid table(s)" >&2
    exit 2
  fi
  if [ "$(cat "$STUB/dump-hangs-of" 2>/dev/null)" = "$schema" ]; then
    exec sleep 60
  fi
done
if [ ! -f "$STUB/dump-truncated" ] && [ "$(cat "$STUB/dump-truncated-of" 2>/dev/null)" != "$schema" ]; then
  printf '\n-- Dump completed on 2026-12-31  2:00:01\n'
fi
`

// databaseScriptHost is the harness of the backup scripts: one volume, one MariaDB and
// one bucket that several runs share.
type databaseScriptHost struct {
	t   *testing.T
	dir string
}

// databaseScriptRun is the end of one run.
type databaseScriptRun struct {
	exit    int
	output  string
	message string
}

// databaseScriptPassword holds a quote, a backslash and the characters a shell
// expands, so a password that reached an argument or a printed line shows.
const databaseScriptPassword = `root'pw\"z$HOME`

func newDatabaseScriptHost(t *testing.T) *databaseScriptHost {
	t.Helper()
	if err := exec.CommandContext(t.Context(), moveScriptBash, "-c", `[ "${BASH_VERSINFO[0]}" -ge 4 ] && command -v flock`).Run(); err != nil {
		t.Skipf("%s with bash 4 and flock is unavailable; the backup scripts cannot be exercised here", moveScriptBash)
	}
	h := &databaseScriptHost{t: t, dir: t.TempDir()}
	for _, name := range []string{"volume", "db", "bin"} {
		NewWithT(t).Expect(os.MkdirAll(filepath.Join(h.dir, name), 0o750)).To(Succeed())
	}
	NewWithT(t).Expect(os.WriteFile(filepath.Join(h.dir, "bin", "mariadb-dump"), []byte(databaseDumpStub), 0o700)).To(Succeed()) //nolint:gosec // G306: the script executes it
	return h
}

// table creates a table with its rows, and its schema.
func (h *databaseScriptHost) table(schema, name, rows string) {
	h.t.Helper()
	h.write(filepath.Join("db", schema, name), rows)
}

func (h *databaseScriptHost) write(name, content string) {
	h.t.Helper()
	path := filepath.Join(h.dir, name)
	NewWithT(h.t).Expect(os.MkdirAll(filepath.Dir(path), 0o750)).To(Succeed())
	NewWithT(h.t).Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

func (h *databaseScriptHost) remove(name string) {
	h.t.Helper()
	NewWithT(h.t).Expect(os.RemoveAll(filepath.Join(h.dir, name))).To(Succeed())
}

func (h *databaseScriptHost) read(name string) string {
	h.t.Helper()
	content, err := os.ReadFile(filepath.Join(h.dir, name)) //nolint:gosec // G304: a file of the test's own directory
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	return string(content)
}

// volume lists what is on the volume, without the lock file.
func (h *databaseScriptHost) volume() []string {
	h.t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.dir, "volume"))
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	var names []string
	for _, entry := range entries {
		if entry.Name() != ".lock" {
			names = append(names, entry.Name())
		}
	}
	return names
}

// dump puts a dump on the volume.
func (h *databaseScriptHost) dump(name string, lines ...string) {
	h.t.Helper()
	h.write(filepath.Join("volume", name), h.gzip(strings.Join(lines, "\n")+"\n"))
}

func (h *databaseScriptHost) gzip(content string) string {
	h.t.Helper()
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	_, err := writer.Write([]byte(content))
	NewWithT(h.t).Expect(errors.Join(err, writer.Close())).To(Succeed())
	return packed.String()
}

// unpack returns the content of a dump on the volume.
func (h *databaseScriptHost) unpack(name string) string {
	h.t.Helper()
	g := NewWithT(h.t)
	reader, err := gzip.NewReader(strings.NewReader(h.read(filepath.Join("volume", name))))
	g.Expect(err).NotTo(HaveOccurred())
	content, err := io.ReadAll(reader)
	g.Expect(err).NotTo(HaveOccurred())
	return string(content)
}

// command prepares a run of script with env after the stub and prefix.
func (h *databaseScriptHost) command(ctx context.Context, script, prefix string, env []corev1.EnvVar) (*exec.Cmd, string) {
	h.t.Helper()
	run, err := os.MkdirTemp(h.dir, "run-")
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	file := filepath.Join(run, "run.sh")
	NewWithT(h.t).Expect(os.WriteFile(file, []byte(databaseScriptStub+prefix+script), 0o600)).To(Succeed())
	cmd := exec.CommandContext(ctx, moveScriptBash, "-c", `. "$RUN/run.sh"`) //nolint:gosec // G204: a constant command
	cmd.Env = []string{
		"PATH=" + filepath.Join(h.dir, "bin") + ":" + os.Getenv("PATH"), "RUN=" + run, "STUB=" + h.dir, "BACKUP_DIR=" + filepath.Join(h.dir, "volume"),
		"SCRATCH_DIR=" + run, "TERMINATION_LOG=" + filepath.Join(run, "message"), "IMAGE=mariadb:12.3.3",
	}
	for _, v := range env {
		value := v.Value
		if v.ValueFrom != nil {
			value = databaseScriptPassword
		}
		cmd.Env = append(cmd.Env, v.Name+"="+value)
	}
	return cmd, run
}

// run runs script with env and reports its end.
func (h *databaseScriptHost) run(script string, env []corev1.EnvVar) databaseScriptRun {
	h.t.Helper()
	res, _ := h.runIn(script, "", env)
	return res
}

// runIn is run with shell code before the script. It also returns the scratch directory
// of the run.
func (h *databaseScriptHost) runIn(script, prefix string, env []corev1.EnvVar) (databaseScriptRun, string) {
	h.t.Helper()
	g := NewWithT(h.t)
	cmd, dir := h.command(h.t.Context(), script, prefix, env)
	out, err := cmd.CombinedOutput()
	relative, relErr := filepath.Rel(h.dir, dir)
	g.Expect(relErr).NotTo(HaveOccurred())
	res := databaseScriptRun{output: string(out), message: h.read(filepath.Join(relative, "message"))}
	if err != nil {
		var exitErr *exec.ExitError
		g.Expect(errors.As(err, &exitErr)).To(BeTrue(), "the script must fail by exiting: %v", err)
		res.exit = exitErr.ExitCode()
	}
	g.Expect(h.read("argv")).NotTo(ContainSubstring(databaseScriptPassword), "a password reached an argument")
	g.Expect(res.output+res.message).NotTo(ContainSubstring(databaseScriptPassword), "a password reached the output")
	return res, relative
}

// scriptSummary decodes the message of a dump.
func scriptSummary(t *testing.T, res databaseScriptRun) databaseDumpSummary {
	t.Helper()
	g := NewWithT(t)
	g.Expect(res.exit).To(BeZero(), res.output)
	var summary databaseDumpSummary
	g.Expect(json.Unmarshal([]byte(res.message), &summary)).To(Succeed(), res.message)
	return summary
}

// scriptDumpEnv is the environment of a dump of Keystone and Nova, as the operator
// renders it.
func scriptDumpEnv(t *testing.T, reason string, orders ...string) []corev1.EnvVar {
	t.Helper()
	env, err := databaseDumpEnv(databaseServicesControlPlane(), types.NamespacedName{Namespace: "openstack", Name: "openstack-db"},
		reason, retentionOf(reason), []databaseServiceState{
			{service: "keystone", schemas: []string{"keystone"}, installed: "2026.1", asked: "2026.1"},
			{
				service: "nova", schemas: []string{"nova_api", "nova", "nova_cell0"},
				installed: "2026.1", asked: "2026.2", upgrading: true,
			},
		}, orders)
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	return append(env, corev1.EnvVar{Name: "TARGET_HOST", Value: "openstack-db.openstack.svc"},
		corev1.EnvVar{Name: "TARGET_CA", Value: databaseTLSMountPath + "ca.crt"}, secretKeyEnv("TARGET_ROOT_PASSWORD", "root", "password"))
}

func retentionOf(reason string) int32 {
	if reason == databaseDumpReasonSafety {
		return 0
	}
	return 14
}

// withScriptDatabases creates what scriptDumpEnv expects.
func (h *databaseScriptHost) withScriptDatabases() *databaseScriptHost {
	h.t.Helper()
	h.table("mysql", "user", "root")
	h.table("keystone", "project", "admin")
	h.table("nova_api", "cell_mappings", "cell0 cell1")
	h.table("nova", "instances", "one")
	h.table("nova_cell0", "instances", "none")
	return h
}

func TestDatabaseDumpScript(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t).withScriptDatabases()
	h.table("tenant", "orders", "42")
	before := time.Now().UTC().Truncate(time.Second)

	summary := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled, "tenant")))

	g.Expect(summary.File).To(HaveSuffix("-scheduled.sql.gz"))
	order := strings.TrimSuffix(summary.File, ".sql.gz") + "-order-tenant.sql.gz"
	g.Expect(h.volume()).To(ConsistOf(summary.File, order))
	taken, ok := databaseDumpTime(summary.File)
	g.Expect(ok).To(BeTrue())
	g.Expect(taken).To(BeTemporally(">=", before))
	g.Expect(summary.SizeBytes).To(BeEquivalentTo(len(h.read(filepath.Join("volume", summary.File)))))
	g.Expect(summary.Dumps).To(Equal([]databaseDumpFile{{File: summary.File, SizeBytes: summary.SizeBytes}}), "no restore can pick the file of an order")
	g.Expect(summary.Missing).To(BeEmpty())

	content := h.unpack(summary.File)
	first, _, _ := strings.Cut(content, "\n")
	g.Expect(first).To(Equal(`-- c5c3-database-backup {"version":1,"controlPlane":"openstack/controlplane",` +
		`"database":"openstack/openstack-db","services":{"keystone":{"release":"2026.1","schemas":["keystone"]},` +
		`"nova":{"release":"2026.1","target":"2026.2","schemas":["nova_api","nova","nova_cell0"]}}}`))
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	g.Expect(lines[len(lines)-1]).To(HavePrefix("-- Dump completed"))
	g.Expect(content).NotTo(ContainSubstring("tenant"), "an import runs the text of this file as root")
	g.Expect(h.unpack(order)).To(And(ContainSubstring("TABLE orders 42"), Not(ContainSubstring("keystone"))))
	g.Expect(content).NotTo(ContainSubstring("TABLE user"), "the users of the database are not dumped")
	g.Expect(h.read("argv")).To(ContainSubstring("mariadb-dump --ssl-ca=" + databaseTLSMountPath + "ca.crt --ssl-verify-server-cert " +
		"-h openstack-db.openstack.svc -P 3306 -u root --single-transaction --skip-add-locks --skip-no-autocommit " +
		"--routines --events --databases keystone nova_api nova nova_cell0\n"))
	g.Expect(h.read("argv")).To(ContainSubstring("--routines --events --databases tenant\n"))
}

// TestDatabaseDumpScript_OrderThatFails covers an order whose schema mariadb-dump refuses,
// for example for an invalid view. The services and the other orders are saved.
func TestDatabaseDumpScript_OrderThatFails(t *testing.T) {
	for name, marker := range map[string]string{"mariadb-dump fails": "dump-exit-of", "mariadb-dump ended early": "dump-truncated-of"} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t).withScriptDatabases()
			for _, schema := range []string{"broken", "tenant"} {
				h.table(schema, "orders", "42")
			}
			h.write(marker, "broken")
			res := h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonPreUpgrade, "broken", "tenant"))
			summary := scriptSummary(t, res)
			g.Expect(summary.Missing).To(Equal([]string{"broken"}))
			g.Expect(res.output).To(ContainSubstring("left out the schema broken of an order"))
			g.Expect(h.volume()).To(ConsistOf(summary.File, strings.TrimSuffix(summary.File, ".sql.gz")+"-order-tenant.sql.gz"))
		})
	}
}

// TestDatabaseDumpScript_OrderThatHangs covers an order whose owner holds a lock on a table
// of it. The run gives up on that order before its Job is killed and saves the next one.
func TestDatabaseDumpScript_OrderThatHangs(t *testing.T) {
	g := NewWithT(t)
	end, err := strconv.Atoi(databaseOrdersEndSeconds)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(int64(end)).To(BeNumerically("<", databaseJobDeadlineSeconds))

	h := newDatabaseScriptHost(t).withScriptDatabases()
	for _, schema := range []string{"locked", "tenant"} {
		h.table(schema, "orders", "42")
	}
	h.write("dump-hangs-of", "locked")
	// SECONDS is the time since the start of the script.
	res, _ := h.runIn(databaseDumpScript, fmt.Sprintf("SECONDS=%d\n", end-8), scriptDumpEnv(t, databaseDumpReasonPreUpgrade, "locked", "tenant"))
	summary := scriptSummary(t, res)
	g.Expect(summary.Missing).To(Equal([]string{"locked"}))
	g.Expect(res.output).To(MatchRegexp("left out the schema locked of an order: mariadb-dump did not end within [1-4] seconds"))
	g.Expect(h.volume()).To(ConsistOf(summary.File, strings.TrimSuffix(summary.File, ".sql.gz")+"-order-tenant.sql.gz"))
}

func TestDatabaseDumpScript_NothingIsLeftOfABrokenDump(t *testing.T) {
	for name, tc := range map[string]struct{ file, content, want string }{
		"mariadb-dump fails":       {file: "dump-exit", content: "2", want: "DumpFailed: mariadb-dump: Got error: 2013"},
		"mariadb-dump ended early": {file: "dump-truncated", want: "DumpIncomplete: "},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t).withScriptDatabases()
			h.write(tc.file, tc.content)
			res := h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled))
			g.Expect(res.exit).To(Equal(1), res.output)
			g.Expect(res.message).To(HavePrefix(tc.want))
			g.Expect(h.volume()).To(BeEmpty())

			h.remove(tc.file)
			scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled)))
			g.Expect(h.volume()).To(HaveLen(1))
		})
	}
}

// TestDatabaseDumpScript_LeftoverOfAKilledRun covers a file no run could clean up.
func TestDatabaseDumpScript_LeftoverOfAKilledRun(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t).withScriptDatabases()
	h.write("volume/20261230T020000Z-scheduled.sql.gz.tmp", "half")
	h.write("volume/20261230T020000Z-scheduled.sql.gz.fetch", "a download of a restore")
	summary := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled)))
	g.Expect(h.volume()).To(ConsistOf(summary.File, "20261230T020000Z-scheduled.sql.gz.fetch"))
}

func TestDatabaseDumpScript_Schemas(t *testing.T) {
	emptied := func(h *databaseScriptHost) { h.remove("db/nova_cell0/instances") }
	absent := func(h *databaseScriptHost) { h.remove("db/nova_cell0") }
	for name, mutate := range map[string]func(*databaseScriptHost){"absent": absent, "without a table": emptied} {
		t.Run("a schema of a service "+name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t).withScriptDatabases()
			mutate(h)
			res := h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonPreUpgrade))
			g.Expect(res.exit).To(Equal(1), res.output)
			g.Expect(res.message).To(Equal("SchemaMissing: nova_cell0"))
			g.Expect(h.volume()).To(BeEmpty())
		})
		t.Run("a safety dump with a schema "+name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t).withScriptDatabases()
			mutate(h)
			summary := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonSafety)))
			g.Expect(summary.Missing).To(Equal([]string{"nova_cell0"}))
			content := h.unpack(summary.File)
			g.Expect(content).To(HavePrefix(`-- c5c3-database-backup {"version":1,"controlPlane":"openstack/controlplane",` +
				`"database":"openstack/openstack-db","services":{"keystone":{"release":"2026.1","schemas":["keystone"]}}}` + "\n"))
			g.Expect(content).To(ContainSubstring("TABLE cell_mappings"), "what is left of the service is saved")
		})
	}

	t.Run("a schema of an order", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		h.write("db/empty/.keep", "")
		orders := []string{"empty"}
		for i := range 12 {
			orders = append(orders, fmt.Sprintf("gone_%02d", i))
		}
		summary := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled, orders...)))
		g.Expect(summary.Missing).To(Equal(orders[1:11]))
		g.Expect(summary.MissingCount).To(Equal(12))
		g.Expect(h.unpack(strings.TrimSuffix(summary.File, ".sql.gz") + "-order-empty.sql.gz")).To(ContainSubstring("USE `empty`"))
	})

	t.Run("a safety dump without anything to save", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t)
		h.table("mysql", "user", "root")
		res := h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonSafety))
		g.Expect(res.message).To(HavePrefix(`{"file":"",`))
		g.Expect(scriptSummary(t, res).Missing).To(Equal([]string{"keystone", "nova_api", "nova", "nova_cell0"}))
		g.Expect(h.volume()).To(BeEmpty())
	})
}

func TestDatabaseDumpScript_Retention(t *testing.T) {
	const (
		newest   = "20261115T020000Z-scheduled.sql.gz"
		edge     = "20261101T020000Z-pre-upgrade.sql.gz"
		expired  = "20261101T015959Z-safety.sql.gz"
		tenant   = "20261101T020000Z-pre-upgrade-order-tenant.sql.gz"
		ancient  = "20250101T020000Z-scheduled.sql.gz"
		somebody = "notes.sql.gz"
	)
	fill := func(h *databaseScriptHost) {
		for _, name := range []string{newest, edge, tenant, expired, ancient, somebody} {
			h.dump(name, "x")
		}
		h.dump("20250101T020000Z-scheduled-order-tenant.sql.gz", "x")
	}

	t.Run("counts back from the newest dump", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		fill(h)
		h.write("dump-exit", "2")
		for range 2 {
			g.Expect(h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled)).exit).To(Equal(1))
			g.Expect(h.volume()).To(ConsistOf(newest, edge, tenant, somebody), "the file of an order goes with its dump")
		}
	})

	t.Run("keeps the only dump", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		h.dump(ancient, "x")
		h.write("dump-exit", "2")
		g.Expect(h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled)).exit).To(Equal(1))
		g.Expect(h.volume()).To(Equal([]string{ancient}))
	})

	t.Run("a safety dump deletes none", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		fill(h)
		scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonSafety)))
		g.Expect(h.volume()).To(HaveLen(8))
	})
}

func TestDatabaseDumpScript_SummaryIsBounded(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t).withScriptDatabases()
	var names []string
	for day := 1; day <= 25; day++ {
		names = append(names, fmt.Sprintf("202611%02dT020000Z-pre-upgrade.sql.gz", day))
		h.dump(names[len(names)-1], "x")
	}
	orders := make([]string, 0, 30)
	for i := range 30 {
		orders = append(orders, fmt.Sprintf("o%02d_%s", i, strings.Repeat("x", 60)))
	}
	env := scriptDumpEnv(t, databaseDumpReasonSafety, orders...)
	res := h.run(databaseDumpScript, env)
	summary := scriptSummary(t, res)
	g.Expect(len(res.message)).To(BeNumerically("<", 4096))
	g.Expect(summary.MissingCount).To(Equal(30))
	g.Expect(summary.Dumps).To(HaveLen(20))
	listed := make([]string, 0, len(summary.Dumps))
	for _, dump := range summary.Dumps {
		listed = append(listed, dump.File)
	}
	slices.Reverse(names)
	g.Expect(listed).To(Equal(append([]string{summary.File}, names[:19]...)))
}

// TestDatabaseDumpScript_Lock covers the volume lock: a second run waits, a killed
// holder leaves no lock behind, and an image without flock is named.
func TestDatabaseDumpScript_Lock(t *testing.T) {
	// hold keeps the lock until the file release exists.
	const hold = `exec 8>"$BACKUP_DIR/.lock"; flock 8; : >"$STUB/held"; while [ ! -e "$STUB/release" ]; do sleep 0.05; done`
	holder := func(g Gomega, h *databaseScriptHost, ctx context.Context) *exec.Cmd {
		cmd, _ := h.command(ctx, hold, "", nil)
		g.Expect(cmd.Start()).To(Succeed())
		g.Eventually(func() error { _, err := os.Stat(filepath.Join(h.dir, "held")); return err }, "10s", "20ms").Should(Succeed())
		return cmd
	}
	for name, end := range map[string]func(*databaseScriptHost, context.CancelFunc){
		"the holder ends":   func(h *databaseScriptHost, _ context.CancelFunc) { h.write("release", "") },
		"the holder killed": func(_ *databaseScriptHost, kill context.CancelFunc) { kill() },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t).withScriptDatabases()
			ctx, kill := context.WithCancel(t.Context())
			defer kill()
			first := holder(g, h, ctx)

			second, _ := h.command(t.Context(), databaseDumpScript, "", scriptDumpEnv(t, databaseDumpReasonScheduled))
			g.Expect(second.Start()).To(Succeed())
			g.Consistently(h.volume, "500ms", "50ms").Should(BeEmpty())
			g.Expect(h.read("argv")).To(BeEmpty(), "the run talks to nobody before it has the lock")

			end(h, kill)
			_ = first.Wait()
			g.Expect(second.Wait()).To(Succeed())
			g.Expect(h.volume()).To(HaveLen(1))
		})
	}

	t.Run("no flock in the image", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		const without = `command() { if [ "$2" = flock ]; then return 1; fi; builtin command "$@"; }` + "\n"
		res, _ := h.runIn(databaseDumpScript, without, scriptDumpEnv(t, databaseDumpReasonScheduled))
		g.Expect(res.exit).To(Equal(1))
		g.Expect(res.message).To(HavePrefix("LockUnavailable: the MariaDB image mariadb:12.3.3 has no flock"))
		g.Expect(h.volume()).To(BeEmpty())
	})
}

// scheduledRun is one run of the CronJob with s3: the dump, and the upload in the same
// scratch directory when the dump succeeded.
func (h *databaseScriptHost) scheduledRun(remote string) databaseScriptRun {
	h.t.Helper()
	res, scratch := h.runIn(databaseDumpScript, "", scriptDumpEnv(h.t, databaseDumpReasonScheduled))
	if res.exit != 0 {
		return res
	}
	h.write("summary-of-the-dump", res.message)
	prefix := `cp "$STUB/` + scratch + `/summary.json" "$SCRATCH_DIR/"` + "\n"
	upload, _ := h.runIn(databaseUploadScript, prefix, []corev1.EnvVar{{Name: "BACKUP_REMOTE", Value: ":s3:" + remote}})
	return upload
}

func TestDatabaseUploadScript(t *testing.T) {
	const remote = "backups/lab/openstack/openstack-db"
	g := NewWithT(t)
	h := newDatabaseScriptHost(t).withScriptDatabases()
	h.write("bucket.fail", "Failed to copy: connection refused")

	// The bucket is down: the dumps that hold somebody up are complete all the same.
	preUpgrade := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonPreUpgrade))).File
	safety := scriptSummary(t, h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonSafety))).File
	failed := h.scheduledRun(remote)
	g.Expect(failed.exit).To(Equal(1))
	g.Expect(failed.message).To(HavePrefix("UploadFailed: Failed to copy: connection refused"))
	kept := h.volume()
	g.Expect(kept).To(HaveLen(3))
	g.Expect(kept).To(ContainElements(preUpgrade, safety))

	h.remove("bucket.fail")
	uploaded := scriptSummary(t, h.scheduledRun(remote))
	g.Expect(uploaded.File).To(HaveSuffix("-scheduled.sql.gz"))
	g.Expect(uploaded.Dumps).To(HaveLen(4))
	g.Expect(h.read("summary-of-the-dump")).To(ContainSubstring(uploaded.File), "the upload repeats the summary of the dump")
	entries, err := os.ReadDir(filepath.Join(h.dir, "bucket", remote))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(entries).To(HaveLen(4))
	g.Expect(h.read("argv")).To(ContainSubstring("rclone copy " + filepath.Join(h.dir, "volume") + " :s3:" + remote + "/ --include /*.sql.gz\n"))
}

// scriptHeader is the first line of a dump of Keystone at release.
func scriptHeader(release string) string {
	return databaseDumpHeaderPrefix + `{"version":1,"controlPlane":"openstack/lab","database":"openstack/openstack-db",` +
		`"services":{"keystone":{"release":"` + release + `","schemas":["keystone"]}}}`
}

const scriptLastLine = databaseDumpLastLine + " on 2026-01-15  2:00:01"

// scriptTarget is the environment of a restore to stamp. file pins the dump.
func scriptTarget(stamp, file string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "TARGET_STAMP", Value: stamp}, {Name: "DUMP_FILE", Value: file}, {Name: "BACKUP_REMOTE", Value: ":s3:backups/db"},
	}
}

func TestDatabaseVerifyScript(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t)
	names := []string{
		"20260113T020000Z-scheduled.sql.gz", "20260114T093000Z-pre-upgrade.sql.gz",
		"20260114T101500Z-safety.sql.gz", "20260115T020000Z-scheduled.sql.gz",
	}
	for _, name := range names {
		h.dump(name, scriptHeader("2026.1"), "INSERT", scriptLastLine)
	}
	h.write("volume/20260114T110000Z-scheduled.sql.gz.tmp", "a run that was killed")
	h.write("volume/20260114T110000Z-notes.sql.gz", "a file of somebody else")

	for stamp, want := range map[string]string{
		"20260113T020000Z": names[0], // a dump that started at the target time counts
		"20260114T093001Z": names[1],
		"20260114T120000Z": names[2],
		"20270101T000000Z": names[3],
	} {
		res := h.run(databaseVerifyScript, scriptTarget(stamp, ""))
		g.Expect(res.exit).To(BeZero(), res.output)
		var found databaseVerifySummary
		g.Expect(json.Unmarshal([]byte(res.message), &found)).To(Succeed(), res.message)
		g.Expect(found.File).To(Equal(want), stamp)
		g.Expect(found.SizeBytes).To(BeEquivalentTo(len(h.read("volume/" + want))))
		g.Expect(found.Header).To(Equal(databaseDumpHeader{
			Version: "1", ControlPlane: "openstack/lab", Database: "openstack/openstack-db",
			Services: map[string]databaseDumpService{"keystone": {Release: "2026.1", Schemas: []string{"keystone"}}},
		}))
	}

	early := h.run(databaseVerifyScript, scriptTarget("20260113T015959Z", ""))
	g.Expect(early.exit).To(Equal(1))
	g.Expect(early.message).To(Equal("DumpNotFound: there is no dump at or before 20260113T015959Z"))
	g.Expect(h.read("argv")).To(BeEmpty(), "the check needs no client")
}

// A restore that verified a dump works on that one, or on none.
func TestDatabaseVerifyScript_PinnedDump(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t)
	const pinned, newer = "20260113T020000Z-scheduled.sql.gz", "20260114T020000Z-scheduled.sql.gz"
	h.dump(pinned, scriptHeader("2026.1"), scriptLastLine)
	h.dump(newer, scriptHeader("2026.2"), scriptLastLine)

	res := h.run(databaseVerifyScript, scriptTarget("20260120T000000Z", pinned))
	g.Expect(res.exit).To(BeZero(), res.output)
	g.Expect(res.message).To(ContainSubstring(`"file":"` + pinned + `"`))

	h.remove("volume/" + pinned)
	res = h.run(databaseVerifyScript, scriptTarget("20260120T000000Z", pinned))
	g.Expect(res.exit).To(Equal(1))
	g.Expect(res.message).To(Equal("DumpNotFound: " + pinned + " is no longer there"))
}

func TestDatabaseVerifyScript_DamagedDump(t *testing.T) {
	const name = "20260115T020000Z-scheduled.sql.gz"
	for _, tc := range []struct {
		name  string
		write func(h *databaseScriptHost)
		want  string
	}{
		{"truncated file", func(h *databaseScriptHost) {
			packed := h.gzip(scriptHeader("2026.1") + "\nINSERT\n" + scriptLastLine + "\n")
			h.write("volume/"+name, packed[:len(packed)-12])
		}, "DumpCorrupt: " + name + " does not unpack: "},
		{"no last line", func(h *databaseScriptHost) {
			h.dump(name, scriptHeader("2026.1"), "INSERT")
		}, "DumpCorrupt: " + name + " ends before its last line"},
		{"no header", func(h *databaseScriptHost) {
			h.dump(name, "-- MariaDB dump 10.20", scriptLastLine)
		}, "DumpCorrupt: " + name + " has no header of version 1"},
		{"header of another version", func(h *databaseScriptHost) {
			h.dump(name, strings.Replace(scriptHeader("2026.1"), `"version":1,`, `"version":12,`, 1), scriptLastLine)
		}, "DumpCorrupt: " + name + " has no header of version 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t)
			h.dump("20260114T020000Z-scheduled.sql.gz", scriptHeader("2026.1"), scriptLastLine)
			tc.write(h)
			res := h.run(databaseVerifyScript, scriptTarget("20260120T000000Z", ""))
			g.Expect(res.exit).To(Equal(1))
			g.Expect(res.message).To(HavePrefix(tc.want), "the older dump, which is complete, must not take its place")
		})
	}
}

// The header of a dump can be followed by more than a pipe holds, so gzip still writes
// when the script has read enough.
func TestDatabaseVerifyScript_LargeDump(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t)
	h.dump("20260115T020000Z-scheduled.sql.gz", scriptHeader("2026.1"), strings.Repeat("INSERT\n", 200_000), scriptLastLine)
	res := h.run(databaseVerifyScript, scriptTarget("20260120T000000Z", ""))
	g.Expect(res.exit).To(BeZero(), res.output)
}

func TestDatabaseFetchScript(t *testing.T) {
	const older, newer = "20260113T020000Z-scheduled.sql.gz", "20260114T020000Z-scheduled.sql.gz"
	newHost := func(t *testing.T) *databaseScriptHost {
		h := newDatabaseScriptHost(t)
		h.dump(older, scriptHeader("2026.1"), scriptLastLine)
		for _, name := range []string{older, newer} {
			h.write("bucket/backups/db/"+name, h.gzip(scriptHeader("2026.2")+"\n"+scriptLastLine+"\n"))
		}
		return h
	}

	t.Run("a dump only the bucket has", func(t *testing.T) {
		g := NewWithT(t)
		h := newHost(t)
		res := h.run(databaseFetchScript, scriptTarget("20260120T000000Z", ""))
		g.Expect(res.exit).To(BeZero(), res.output)
		g.Expect(h.volume()).To(ConsistOf(older, newer))
		g.Expect(h.read("volume/" + newer)).To(Equal(h.read("bucket/backups/db/" + newer)))
	})
	t.Run("the volume has the newest match", func(t *testing.T) {
		g := NewWithT(t)
		h := newHost(t)
		before := h.read("volume/" + older)
		res := h.run(databaseFetchScript, scriptTarget("20260113T120000Z", ""))
		g.Expect(res.exit).To(BeZero(), res.output)
		g.Expect(h.volume()).To(ConsistOf(older))
		g.Expect(h.read("volume/" + older)).To(Equal(before))
		g.Expect(h.read("argv")).NotTo(ContainSubstring("copyto"))
	})
	t.Run("a pinned dump the volume lost", func(t *testing.T) {
		g := NewWithT(t)
		h := newHost(t)
		h.remove("volume/" + older)
		h.dump(newer, scriptHeader("2026.2"), scriptLastLine)
		res := h.run(databaseFetchScript, scriptTarget("20260120T000000Z", older))
		g.Expect(res.exit).To(BeZero(), res.output)
		g.Expect(h.volume()).To(ConsistOf(older, newer))
	})
	t.Run("the bucket does not answer", func(t *testing.T) {
		g := NewWithT(t)
		h := newHost(t)
		h.write("bucket.fail", "Failed to lsf: connection refused")
		res := h.run(databaseFetchScript, scriptTarget("20260120T000000Z", ""))
		g.Expect(res.exit).To(Equal(1))
		g.Expect(res.message).To(Equal("DumpReadFailed: listing :s3:backups/db: Failed to lsf: connection refused"))
	})
	t.Run("a download that breaks off", func(t *testing.T) {
		g := NewWithT(t)
		h := newHost(t)
		h.write("download.fail", "Failed to copyto: unexpected EOF")
		res := h.run(databaseFetchScript, scriptTarget("20260120T000000Z", ""))
		g.Expect(res.exit).To(Equal(1))
		g.Expect(res.message).To(Equal("DumpReadFailed: downloading " + newer + ": Failed to copyto: unexpected EOF"))
		g.Expect(h.volume()).To(ConsistOf(older), "nothing of it stays")
	})
}

// A scheduled run leaves a download alone, and a check removes one that was abandoned.
func TestDatabaseVerifyScript_AbandonedDownload(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t).withScriptDatabases()
	const running, abandoned = "20260114T020000Z-scheduled.sql.gz.fetch", "20260113T020000Z-scheduled.sql.gz.fetch"
	h.write("volume/"+running, "half")
	h.write("volume/"+abandoned, "half")
	old := time.Now().Add(-25 * time.Hour)
	g.Expect(os.Chtimes(filepath.Join(h.dir, "volume", abandoned), old, old)).To(Succeed())

	g.Expect(h.run(databaseDumpScript, scriptDumpEnv(t, databaseDumpReasonScheduled)).exit).To(BeZero())
	g.Expect(h.volume()).To(ContainElements(running, abandoned))
	g.Expect(h.run(databaseVerifyScript, scriptTarget("20990101T000000Z", "")).exit).To(BeZero())
	g.Expect(h.volume()).To(ContainElement(running))
	g.Expect(h.volume()).NotTo(ContainElement(abandoned))
}

// scriptImport is the environment of an import of Keystone and Nova from the dump file on
// the volume into a MariaDB with two nodes.
func (h *databaseScriptHost) scriptImport(file string) []corev1.EnvVar {
	h.t.Helper()
	m := backupMariaDB()
	m.Spec.Replicas = 2
	env := databaseImportEnv(m, c5c3v1alpha1.DatabaseRestoreDumpStatus{
		File: file, SizeBytes: int64(len(h.read(filepath.Join("volume", file)))),
	}, []databaseServiceState{
		{service: "keystone", schemas: []string{"keystone"}},
		{service: "nova", schemas: []string{"nova_api", "nova", "nova_cell0"}},
	})
	return append(env, corev1.EnvVar{Name: "TARGET_HOST", Value: databaseNodeHosts(m)[0]},
		secretKeyEnv("TARGET_ROOT_PASSWORD", "root", "password"))
}

// databases returns the rows of every table by schema and name.
func (h *databaseScriptHost) databases() map[string]string {
	h.t.Helper()
	files, err := filepath.Glob(filepath.Join(h.dir, "db", "*", "*"))
	NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
	rows := map[string]string{}
	for _, file := range files {
		name, err := filepath.Rel(h.dir, file)
		NewWithT(h.t).Expect(err).NotTo(HaveOccurred())
		rows[strings.TrimPrefix(name, "db/")] = h.read(name)
	}
	return rows
}

// dumpedAndChanged takes a dump of the databases of withScriptDatabases and of an order,
// and changes them after it.
func (h *databaseScriptHost) dumpedAndChanged() (file string, dumped map[string]string) {
	h.t.Helper()
	h.withScriptDatabases().table("tenant", "orders", "42")
	dumped = h.databases()
	file = scriptSummary(h.t, h.run(databaseDumpScript, scriptDumpEnv(h.t, databaseDumpReasonScheduled, "tenant"))).File
	h.table("keystone", "project", "none")
	h.table("keystone", "younger", "created after the dump")
	h.table("nova", "instances", "one two")
	h.table("tenant", "orders", "43")
	return file, dumped
}

func TestDatabaseImportScript(t *testing.T) {
	g := NewWithT(t)
	h := newDatabaseScriptHost(t)
	file, want := h.dumpedAndChanged()

	res := h.run(databaseImportScript, h.scriptImport(file))
	g.Expect(res.exit).To(BeZero(), res.output)
	want["tenant/orders"] = "43"
	g.Expect(h.databases()).To(Equal(want), "a younger table is gone, and the schema of the order is left alone")
	g.Expect(h.read("created")).To(HavePrefix("SET SESSION foreign_key_checks=0; CREATE OR REPLACE DATABASE `keystone` " +
		"CHARACTER SET utf8mb3 COLLATE utf8mb3_general_ci\n"))
	argv := h.read("argv")
	g.Expect(argv).To(ContainSubstring("-h openstack-db-0.openstack-db-internal.openstack.svc -P 3306 -u root -N -B --one-database keystone\n"))
	g.Expect(argv).To(ContainSubstring("-h openstack-db-1.openstack-db-internal.openstack.svc"), "every node is asked for sessions")
	g.Expect(h.volume()).To(ConsistOf(file, strings.TrimSuffix(file, ".sql.gz")+"-order-tenant.sql.gz"))
}

// TestDatabaseImportScript_ChangesNothing covers what stops an import before the first
// schema is dropped.
func TestDatabaseImportScript_ChangesNothing(t *testing.T) {
	const second = "openstack-db-1.openstack-db-internal.openstack.svc"
	for name, tc := range map[string]struct {
		change func(h *databaseScriptHost, file string)
		want   string
	}{
		"a session on the second node": {
			change: func(h *databaseScriptHost, _ string) {
				h.write("sessions-"+second, "nova@10.0.0.7:41234\nkeystone@10.0.0.8:5000\n")
			},
			want: "DatabaseInUse: nova@10.0.0.7:41234, keystone@10.0.0.8:5000",
		},
		"a node that does not answer": {
			change: func(h *databaseScriptHost, _ string) { h.write("unreachable-"+second, "") },
			want:   "ImportFailed: asking " + second + " for sessions: ERROR 2002",
		},
		"another file": {
			change: func(h *databaseScriptHost, file string) {
				h.write("volume/"+file, h.read("volume/"+file)+"x")
			},
			want: "DumpChanged: ",
		},
		"no file": {
			change: func(h *databaseScriptHost, file string) { h.remove("volume/" + file) },
			want:   "DumpChanged: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t)
			file, _ := h.dumpedAndChanged()
			env := h.scriptImport(file)
			tc.change(h, file)
			before := h.databases()
			res := h.run(databaseImportScript, env)
			g.Expect(res.exit).To(Equal(1))
			g.Expect(res.message).To(HavePrefix(tc.want))
			g.Expect(h.databases()).To(Equal(before))
			g.Expect(h.read("created")).To(BeEmpty())
		})
	}

	t.Run("a dump without one of the schemas", func(t *testing.T) {
		g := NewWithT(t)
		h := newDatabaseScriptHost(t).withScriptDatabases()
		const file = "20260115T020000Z-scheduled.sql.gz"
		h.dump(file, scriptHeader("2026.1"), "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `keystone` /*!40100 DEFAULT CHARACTER SET utf8mb3 */;",
			"USE `keystone`;", scriptLastLine)
		res := h.run(databaseImportScript, h.scriptImport(file))
		g.Expect(res.exit).To(Equal(1))
		g.Expect(res.message).To(Equal("DumpChanged: " + file + " does not create the schema nova_api"))
		g.Expect(h.read("created")).To(BeEmpty())
	})
}

// TestDatabaseImportScript_RunsAgain covers an import that ended halfway.
func TestDatabaseImportScript_RunsAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		marker  string
		message string
	}{
		"killed":               {marker: "import-dies"},
		"a client that failed": {marker: "import-fails", message: "ImportFailed: schema nova_api: ERROR 1114 (HY000) at line 40: The table 'cell_mappings' is full"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			h := newDatabaseScriptHost(t)
			file, want := h.dumpedAndChanged()
			h.write(tc.marker, "cell_mappings")
			res := h.run(databaseImportScript, h.scriptImport(file))
			g.Expect(res.exit).NotTo(BeZero())
			g.Expect(strings.TrimSpace(res.message)).To(Equal(tc.message))
			g.Expect(h.databases()).To(HaveKeyWithValue("nova/instances", "one two"), "the import stopped before this schema")

			h.remove(tc.marker)
			g.Expect(h.run(databaseImportScript, h.scriptImport(file)).exit).To(BeZero())
			want["tenant/orders"] = "43"
			g.Expect(h.databases()).To(Equal(want))
		})
	}
}
