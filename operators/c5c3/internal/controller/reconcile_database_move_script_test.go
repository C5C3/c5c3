// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	builderpki "github.com/mariadb-operator/mariadb-operator/v26/pkg/builder/pki"
	. "github.com/onsi/gomega"
)

// moveScriptBash runs the scripts of a move. The MariaDB image carries bash 5;
// the scripts read arrays with mapfile, which bash 3.2 lacks.
const moveScriptBash = "/bin/bash"

// The passwords of a script run. Each holds a quote, a backslash and the
// characters a shell expands, so a password that reached an argument or a
// printed line, or SQL without escaping, shows in the assertions.
const (
	moveAdminPassword    = `adm'in\pa$s"x`
	moveKeystonePassword = `ks'pw\$HOME`
	moveRootPassword     = `root'pw\"z`
)

// moveScriptStub stands in for mariadb and mariadb-dump as shell functions, so
// a script reaches them with its arguments intact. Every call appends its
// arguments to $STUB/argv and host, user and MYSQL_PWD to $STUB/auth; a call
// without MYSQL_PWD fails. SQL on stdin is appended to $STUB/stdin. The
// answers come from $STUB/fixtures/<host>/<name>, or fail with the text of
// <name>.fail. The channel exists while $STUB/channel holds its status row.
// A target pod answers with the options of a move target unless it has a
// target-options fixture, and the source with the position 0-1-208 unless it
// has a source-position fixture. A source with the fixture no-wsrep has no
// variable wsrep_sync_wait. mariadb-dump prints the same rows for every host
// without a dump fixture. A processlist fixture is emptied by its first read
// (the sessions ended on their own), or with processlist.stays by a KILL that
// succeeds. The statement of end_session is answered as the server runs it:
// with FORCE 0 it leaves a session alone while the fixture kill.in-use
// exists, ERROR 1094 leaves the statement without an error, and a session it
// ends is printed. sleep advances SECONDS by 10 instead of waiting.
const moveScriptStub = `
sleep() {
  SECONDS=$((SECONDS + 10))
}

mariadb() {
  printf '%s\n' "$*" >>"$STUB/argv"
  if [ -z "${MYSQL_PWD:-}" ]; then
    echo "stub: MYSQL_PWD is empty" >&2
    return 9
  fi
  local host="" user="" sql="" header=1
  while [ $# -gt 0 ]; do
    case $1 in
      -h) host=$2; shift 2 ;;
      -u) user=$2; shift 2 ;;
      -e) sql=$2; shift 2 ;;
      -N) header=0; shift ;;
      *) shift ;;
    esac
  done
  printf '%s\t%s\t%s\n' "$host" "$user" "$MYSQL_PWD" >>"$STUB/auth"
  if [ -z "$sql" ]; then
    cat >>"$STUB/stdin"
    return 0
  fi
  respond "$host" "$sql" "$header"
}

mariadb-dump() {
  printf '%s\n' "$*" >>"$STUB/argv"
  [ -n "${MYSQL_PWD:-}" ] || return 9
  local host="" user=""
  while [ $# -gt 0 ]; do
    case $1 in
      -h) host=$2; shift 2 ;;
      -u) user=$2; shift 2 ;;
      *) shift ;;
    esac
  done
  printf '%s\t%s\t%s\n' "$host" "$user" "$MYSQL_PWD" >>"$STUB/auth"
  if [ -e "$STUB/fixtures/$host/dump" ] || [ -e "$STUB/fixtures/$host/dump.fail" ]; then
    answer "$host" dump
    return
  fi
  printf "CHANGE MASTER TO MASTER_LOG_FILE='binlog.000001', MASTER_LOG_POS=4;\nCREATE TABLE t (id int);\n"
}

answer() {
  local f="$STUB/fixtures/$1/$2"
  if [ -f "$f.fail" ]; then
    cat "$f.fail" >&2
    return 1
  fi
  # A .turns fixture answers with one of its lines per call, in turn, the way
  # an address that balances connections over several nodes does.
  if [ -f "$f.turns" ]; then
    head -n 1 "$f.turns"
    { tail -n +2 "$f.turns"; head -n 1 "$f.turns"; } >"$f.next"
    mv "$f.next" "$f.turns"
    return 0
  fi
  if [ -f "$f" ]; then
    cat "$f"
  fi
}

respond() {
  local host=$1 sql=$2 header=$3
  case $sql in
    'SHOW GRANTS FOR CURRENT_USER') answer "$host" admin-grants ;;
    'SELECT COUNT(*) FROM information_schema.TABLES'*) answer "$host" table-count ;;
    'SELECT TABLE_NAME FROM information_schema.TABLES'*) answer "$host" first-table ;;
    'SELECT User, Host FROM mysql.user'*) answer "$host" entries ;;
    'SHOW GRANTS FOR '*) answer "$host" "grants-$(printf '%s' "${sql#SHOW GRANTS FOR }" | tr -d "'")" ;;
    'SELECT Db FROM mysql.db'*) answer "$host" pattern-grants ;;
    'SHOW GLOBAL VARIABLES'*) answer "$host" variables ;;
    "SHOW GLOBAL STATUS LIKE 'wsrep_cluster_size'") answer "$host" cluster-size ;;
    "SHOW GLOBAL STATUS LIKE 'wsrep_gcomm_uuid'") answer "$host" gcomm-uuid ;;
    'SELECT @@server_id, @@log_bin, @@log_slave_updates')
      if [ -e "$STUB/fixtures/$host/target-options" ]; then
        answer "$host" target-options
      else
        printf '4201\t1\t1\n'
      fi
      ;;
    'SHOW ALL SLAVES STATUS')
      if [ -f "$STUB/fixtures/$host/slaves.fail" ]; then
        cat "$STUB/fixtures/$host/slaves.fail" >&2
        return 1
      fi
      if [ -s "$STUB/channel" ]; then
        if [ "$header" = 1 ]; then
          printf 'Connection_name\tSlave_IO_Running\tSlave_SQL_Running\tSeconds_Behind_Master\tLast_IO_Errno\tLast_SQL_Errno\tLast_IO_Error\tLast_SQL_Error\tReplicate_Do_DB\n'
        fi
        cat "$STUB/channel"
      fi
      ;;
    'STOP SLAVE '*) : >"$STUB/channel" ;;
    "SHOW SESSION VARIABLES LIKE 'wsrep_sync_wait'")
      if [ -e "$STUB/fixtures/$host/sync-wait.fail" ]; then
        answer "$host" sync-wait
      elif [ ! -e "$STUB/fixtures/$host/no-wsrep" ]; then
        printf 'wsrep_sync_wait\t0\n'
      fi
      ;;
    'SET SESSION wsrep_sync_wait = 1; SELECT @@gtid_binlog_pos' | 'SELECT @@gtid_binlog_pos')
      if [ -e "$STUB/fixtures/$host/no-wsrep" ] && [ "$sql" != 'SELECT @@gtid_binlog_pos' ]; then
        echo "ERROR 1193 (HY000) at line 1: Unknown system variable 'wsrep_sync_wait'" >&2
        return 1
      fi
      if [ -e "$STUB/fixtures/$host/source-position" ] || [ -e "$STUB/fixtures/$host/source-position.fail" ]; then
        answer "$host" source-position
      else
        echo 0-1-208
      fi
      ;;
    'SELECT MASTER_GTID_WAIT'*) answer "$host" gtid-wait ;;
    'SELECT CONNECTION_ID()') echo 100 ;;
    'SELECT p.ID'*)
      answer "$host" processlist
      if [ -f "$STUB/fixtures/$host/processlist" ] && [ ! -e "$STUB/fixtures/$host/processlist.stays" ]; then
        : >"$STUB/fixtures/$host/processlist"
      fi
      ;;
    'BEGIN NOT ATOMIC DECLARE EXIT HANDLER FOR 1094 BEGIN END; IF '*)
      local id=${sql##*KILL CONNECTION } force=${sql#*BEGIN END; IF }
      id=${id%%;*}
      force=${force%% *}
      if [ "$force" = 0 ] && [ -e "$STUB/fixtures/$host/kill.in-use" ]; then
        return 0
      fi
      if grep -qs 'ERROR 1094' "$STUB/fixtures/$host/kill.fail"; then
        return 0
      fi
      answer "$host" kill || return 1
      printf '%s %s\n' "$host" "$id" >>"$STUB/killed"
      echo "$id"
      if [ -e "$STUB/fixtures/$host/processlist.stays" ]; then
        : >"$STUB/fixtures/$host/processlist"
      fi
      ;;
    'DELETE FROM '*) answer "$host" keystone-write ;;
    'REVOKE SELECT'*) printf '%s\n' "$sql" >>"$STUB/grants"; answer "$host" revoke-select ;;
    'REVOKE ALL'* | 'GRANT '*) printf '%s\n' "$sql" >>"$STUB/grants" ;;
    'DROP DATABASE '*) printf '%s\n' "$sql" >>"$STUB/stdin" ;;
    *)
      echo "stub: unexpected SQL on $host: $sql" >&2
      return 8
      ;;
  esac
}
`

// moveScriptRun is one run of a move script against the stub.
type moveScriptRun struct {
	exit   int
	output string
	argv   string
	auth   string
	stdin  string
	grants string
	killed string
	dir    string
}

// moveScriptEnv is the environment of every run: a source at db.brownfield
// with the node list, the three accounts, and a target of three pods.
func moveScriptEnv(method string) map[string]string {
	return map[string]string{
		"MOVE_METHOD":           method,
		"SOURCE_HOST":           "db.brownfield",
		"SOURCE_PORT":           "3307",
		"SOURCE_DATABASE":       "keystone",
		"SOURCE_NODES":          "db.brownfield:3307",
		"SOURCE_ADMIN_USER":     "c5c3_move",
		"SOURCE_ADMIN_PASSWORD": moveAdminPassword,
		"KEYSTONE_DB_USER":      "keystone",
		"KEYSTONE_DB_PASSWORD":  moveKeystonePassword,
		"TARGET_NAME":           "takeover-mariadb",
		"TARGET_DOMAIN":         "takeover-mariadb-internal.default.svc",
		"TARGET_HOST":           "takeover-mariadb-0.takeover-mariadb-internal.default.svc",
		"TARGET_REPLICAS":       "3",
		"TARGET_ROOT_PASSWORD":  moveRootPassword,
		"TARGET_CA":             databaseMoveTargetTLSMountPath + "ca.crt",
	}
}

// withSourceTLS adds the TLS files of the source to env: the CA, and the client
// key pair with clientCert.
func withSourceTLS(env map[string]string, clientCert bool) map[string]string {
	env["SOURCE_CA"] = databaseMoveSourceTLSMountPath + "ca.crt"
	if clientCert {
		env["SOURCE_CERT"] = databaseMoveSourceTLSMountPath + "tls.crt"
		env["SOURCE_KEY"] = databaseMoveSourceTLSMountPath + "tls.key"
	}
	return env
}

// healthyMoveSource returns the fixtures of a source node that passes every
// check: an admin account with ALL PRIVILEGES ON *.* WITH GRANT OPTION, one
// Keystone entry with exactly ALL PRIVILEGES on keystone, twelve tables, and
// the binlog options Replication needs.
func healthyMoveSource() map[string]string {
	return map[string]string{
		"admin-grants": "GRANT ALL PRIVILEGES ON *.* TO `c5c3_move`@`%` WITH GRANT OPTION\n",
		"table-count":  "12\n",
		"first-table":  "access_rule\n",
		"entries":      "keystone\t%\n",
		"grants-keystone@%": "GRANT USAGE ON *.* TO `keystone`@`%` IDENTIFIED BY PASSWORD '*0D3CED9BEC10A777AEC23CCC353A8C08A633045E'\n" +
			"GRANT ALL PRIVILEGES ON `keystone`.* TO `keystone`@`%`\n",
		"variables": "binlog_format\tROW\nlog_bin\tON\nserver_id\t1\nwsrep_on\tOFF\n",
	}
}

// moveChannelRow is the status row of a healthy channel.
const moveChannelRow = "keystone-move\tYes\tYes\t0\t0\t0\t\t\tkeystone\n"

// runMoveScript runs script after databaseMoveScriptPrelude with env, the
// fixtures per host and the channel row (empty for no channel).
func runMoveScript(t *testing.T, script string, env map[string]string, fixtures map[string]map[string]string,
	channel string,
) moveScriptRun {
	t.Helper()
	g := NewGomegaWithT(t)
	if _, err := exec.LookPath(moveScriptBash); err != nil {
		t.Skipf("%s is unavailable; the move scripts cannot be exercised here: %v", moveScriptBash, err)
	}
	if err := exec.CommandContext(t.Context(), moveScriptBash, "-c", `[ "${BASH_VERSINFO[0]}" -ge 4 ]`).Run(); err != nil {
		t.Skipf("%s is older than bash 4; the move scripts cannot be exercised here", moveScriptBash)
	}
	dir := t.TempDir()
	for host, files := range fixtures {
		g.Expect(os.MkdirAll(filepath.Join(dir, "fixtures", host), 0o750)).To(Succeed())
		for name, content := range files {
			g.Expect(os.WriteFile(filepath.Join(dir, "fixtures", host, name), []byte(content), 0o600)).To(Succeed())
		}
	}
	g.Expect(os.WriteFile(filepath.Join(dir, "channel"), []byte(channel), 0o600)).To(Succeed())
	source := moveScriptStub + databaseMoveScriptPrelude + script
	g.Expect(os.WriteFile(filepath.Join(dir, "run.sh"), []byte(source), 0o600)).To(Succeed())

	// The run is sourced, so the stub functions shadow the clients on PATH.
	cmd := exec.CommandContext(t.Context(), moveScriptBash, "-c", `. "$STUB/run.sh"`)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "STUB=" + dir}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, runErr := cmd.CombinedOutput()
	res := moveScriptRun{output: string(out), dir: dir}
	stub := os.DirFS(dir)
	read := func(name string) string {
		b, err := fs.ReadFile(stub, name)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		g.Expect(err).NotTo(HaveOccurred())
		return string(b)
	}
	res.argv, res.auth, res.stdin = read("argv"), read("auth"), read("stdin")
	res.grants, res.killed = read("grants"), read("killed")
	if runErr != nil {
		var exitErr *exec.ExitError
		g.Expect(errors.As(runErr, &exitErr)).To(BeTrue(), "the script must fail by exiting: %v", runErr)
		res.exit = exitErr.ExitCode()
	}

	// No password reaches an argument or a printed line, and each client
	// gets the password of the account it names.
	for _, pw := range []string{moveAdminPassword, moveKeystonePassword, moveRootPassword} {
		g.Expect(res.argv).NotTo(ContainSubstring(pw), "a password reached an argument")
		g.Expect(res.output).NotTo(ContainSubstring(pw), "a password reached the output:\n%s", res.output)
	}
	wantPassword := map[string]string{
		"c5c3_move": moveAdminPassword, "keystone": moveKeystonePassword, "root": moveRootPassword,
	}
	for line := range strings.Lines(strings.TrimSuffix(res.auth, "\n")) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
		g.Expect(f).To(HaveLen(3), line)
		g.Expect(f[2]).To(Equal(wantPassword[f[1]]), "the password of %s on %s", f[1], f[0])
		if f[1] == "root" {
			g.Expect(f[0]).To(HaveSuffix(".takeover-mariadb-internal.default.svc"), "root is used on the target only")
		}
	}
	// Every client verifies its server when the run has a CA for it, and turns TLS
	// off otherwise.
	sourceFlags, targetFlags := "--skip-ssl -h ", "--skip-ssl -h "
	if env["TARGET_CA"] != "" {
		targetFlags = "--ssl-ca=/etc/c5c3/target-db-tls/ca.crt --ssl-verify-server-cert -h "
	}
	if env["SOURCE_CA"] != "" {
		sourceFlags = "--ssl-ca=/etc/c5c3/source-db-tls/ca.crt --ssl-verify-server-cert -h "
	}
	if env["SOURCE_CERT"] != "" {
		sourceFlags = "--ssl-ca=/etc/c5c3/source-db-tls/ca.crt --ssl-verify-server-cert " +
			"--ssl-cert=/etc/c5c3/source-db-tls/tls.crt --ssl-key=/etc/c5c3/source-db-tls/tls.key -h "
	}
	for line := range strings.Lines(res.argv) {
		switch {
		case strings.Contains(line, "-h db"):
			g.Expect(line).To(HavePrefix(sourceFlags), "a client of the source: %s", line)
		case strings.Contains(line, "-h takeover-mariadb"):
			g.Expect(line).To(HavePrefix(targetFlags), "a client of the target: %s", line)
		default:
			t.Fatalf("a client of an unknown host: %s", line)
		}
	}
	return res
}

// failLines returns the FAIL: lines of output.
func failLines(output string) []string {
	var lines []string
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, "FAIL: ") {
			lines = append(lines, strings.TrimSuffix(line, "\n"))
		}
	}
	return lines
}

// moveScripts holds every script of a move by its step.
var moveScripts = map[string]string{
	databaseMoveStepPrereq:        databaseMovePrereqScript,
	databaseMoveStepSeed:          databaseMoveSeedScript,
	databaseMoveStepChannelCheck:  databaseMoveChannelCheckScript,
	databaseMoveStepFreeze:        databaseMoveFreezeScript,
	databaseMoveStepCatchup:       databaseMoveCatchupScript,
	databaseMoveStepUnfreeze:      databaseMoveUnfreezeScript,
	databaseMoveStepChannelRemove: databaseMoveChannelRemoveScript,
}

// TestDatabaseMoveScripts_VerifyTheServers runs every script against a source
// without TLS, one with a CA and one that also asks for a client certificate.
// runMoveScript checks the TLS flags of each client the script starts. No client
// carries a flag that turns the verification of a server with TLS off.
func TestDatabaseMoveScripts_VerifyTheServers(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(moveScripts).To(HaveLen(len(databaseMoveSteps)))
	fixtures := map[string]map[string]string{
		"db.brownfield": healthyMoveSource(),
		"takeover-mariadb-0.takeover-mariadb-internal.default.svc": {"gtid-wait": "0\n"},
	}
	fixtures["db.brownfield"]["keystone-write.fail"] = "ERROR 1142 (42000): DELETE command denied\n"
	fixtures["db.brownfield"]["processlist"] = "7\tSleep\t0\n"
	fixtures["db.brownfield"]["processlist.stays"] = ""
	for name, env := range map[string]func() map[string]string{
		"clear text":             func() map[string]string { return moveScriptEnv("Replication") },
		"CA":                     func() map[string]string { return withSourceTLS(moveScriptEnv("Replication"), false) },
		"CA and client key pair": func() map[string]string { return withSourceTLS(moveScriptEnv("Replication"), true) },
	} {
		for step, script := range moveScripts {
			t.Run(name+"/"+step, func(t *testing.T) {
				g := NewGomegaWithT(t)
				channel := moveChannelRow
				if step == databaseMoveStepSeed {
					channel = ""
				}
				run := runMoveScript(t, script, env(), fixtures, channel)
				g.Expect(run.exit).To(BeZero(), run.output)
				g.Expect(run.argv).NotTo(BeEmpty())
				g.Expect(run.argv).NotTo(ContainSubstring("--skip-ssl-verify-server-cert"))
			})
		}
	}
}

// TestDatabaseMoveScripts_Parse runs bash -n over every script of a move.
func TestDatabaseMoveScripts_Parse(t *testing.T) {
	if _, err := exec.LookPath(moveScriptBash); err != nil {
		t.Skipf("%s is unavailable: %v", moveScriptBash, err)
	}
	for name, script := range moveScripts {
		cmd := exec.CommandContext(t.Context(), moveScriptBash, "-n")
		cmd.Stdin = strings.NewReader(databaseMoveScriptPrelude + script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("bash -n %s: %v\n%s", name, err, out)
		}
	}
}

// TestDatabaseMovePrereqScript_TargetServerID pins the server_id the
// prerequisites check refuses to the one the target renders.
func TestDatabaseMovePrereqScript_TargetServerID(t *testing.T) {
	g := NewGomegaWithT(t)
	id := strconv.Itoa(databaseMoveTargetServerID)
	g.Expect(databaseMovePrereqScript).To(ContainSubstring(`"$(variable server_id)" = ` + id))
	g.Expect(databaseMoveTargetServerIDLine).To(Equal("server_id=" + id))
}

// TestDatabaseMovePrereqScript pins the findings of the prerequisites check:
// one FAIL line per finding, each naming the node, and the binlog options
// checked for Replication only.
func TestDatabaseMovePrereqScript(t *testing.T) {
	const node = "db.brownfield"
	for _, tc := range []struct {
		name   string
		method string
		nodes  string
		mutate func(f map[string]map[string]string)
		want   []string
	}{
		{name: "healthy Replication source", method: "Replication"},
		{name: "DumpRestore skips the binlog options", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["variables"] = "binlog_format\tSTATEMENT\nlog_bin\tOFF\nserver_id\t4201\n"
		}},
		{name: "binlog options", method: "Replication", mutate: func(f map[string]map[string]string) {
			f[node]["variables"] = "binlog_format\tMIXED\nlog_bin\tOFF\nserver_id\t4201\nwsrep_on\tOFF\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: log_bin is OFF; Replication needs log_bin=ON",
			"FAIL: db.brownfield:3307: binlog_format is MIXED; Replication needs binlog_format=ROW",
			"FAIL: db.brownfield:3307: server_id is 4201, the server_id of the move target; give the source another one",
		}},
		{name: "Galera options", method: "Replication", mutate: func(f map[string]map[string]string) {
			f[node]["variables"] = "binlog_format\tROW\nlog_bin\tON\nserver_id\t1\nwsrep_on\tON\n" +
				"wsrep_gtid_mode\tOFF\nlog_slave_updates\tOFF\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: wsrep_gtid_mode is OFF; a Galera source needs wsrep_gtid_mode=ON",
			"FAIL: db.brownfield:3307: log_slave_updates is OFF; a Galera source needs log_slave_updates=ON",
		}},
		{name: "empty database", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["table-count"] = "0\n"
		}, want: []string{"FAIL: db.brownfield:3307: database keystone holds no table"}},
		{name: "admin privileges", method: "Replication", mutate: func(f map[string]map[string]string) {
			f[node]["admin-grants"] = "GRANT SELECT, REPLICATION SLAVE ON *.* TO `c5c3_move`@`%`\n" +
				"GRANT ALL PRIVILEGES ON `keystone`.* TO `c5c3_move`@`%`\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: the admin account lacks CONNECTION ADMIN ON *.*",
			"FAIL: db.brownfield:3307: the admin account lacks PROCESS ON *.*",
			"FAIL: db.brownfield:3307: the admin account lacks BINLOG MONITOR ON *.*",
			"FAIL: db.brownfield:3307: the admin account lacks ALL PRIVILEGES ON keystone.* WITH GRANT OPTION",
		}},
		{name: "admin with scoped grants", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["admin-grants"] = "GRANT PROCESS, CONNECTION ADMIN ON *.* TO `c5c3_move`@`%`\n" +
				"GRANT SELECT ON `mysql`.* TO `c5c3_move`@`%`\n" +
				"GRANT ALL PRIVILEGES ON `keystone`.* TO `c5c3_move`@`%` WITH GRANT OPTION\n"
		}},
		{name: "admin cannot read mysql", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["admin-grants"] = "GRANT PROCESS, CONNECTION ADMIN ON *.* TO `c5c3_move`@`%`\n" +
				"GRANT ALL PRIVILEGES ON `keystone`.* TO `c5c3_move`@`%` WITH GRANT OPTION\n"
		}, want: []string{"FAIL: db.brownfield:3307: the admin account lacks SELECT ON mysql.*"}},
		{name: "Keystone account entries", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["entries"] = "keystone\t%\nkeystone\t10.%\nkeystone\tlocalhost\n"
			f[node]["grants-keystone@%"] = "GRANT RELOAD ON *.* TO `keystone`@`%`\n" +
				"GRANT ALL PRIVILEGES ON `keystone`.* TO `keystone`@`%` WITH GRANT OPTION\n"
			f[node]["grants-keystone@10.%"] = "GRANT USAGE ON *.* TO `keystone`@`10.%`\n" +
				"GRANT SELECT, INSERT ON `keystone`.* TO `keystone`@`10.%`\n" +
				"GRANT UPDATE ON `keystone`.`user` TO `keystone`@`10.%`\n"
			f[node]["grants-keystone@localhost"] = "GRANT `writer` TO `keystone`@`localhost`\n" +
				"GRANT USAGE ON *.* TO `keystone`@`localhost`\n" +
				"GRANT ALL PRIVILEGES ON `keystone`.* TO `keystone`@`localhost`\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: keystone@% holds global privileges beyond USAGE: RELOAD",
			"FAIL: db.brownfield:3307: keystone@% holds GRANT OPTION on keystone",
			"FAIL: db.brownfield:3307: keystone@10.% does not hold exactly ALL PRIVILEGES on keystone",
			"FAIL: db.brownfield:3307: keystone@10.% holds a table or column grant on keystone, which the freeze does not revoke",
			"FAIL: db.brownfield:3307: keystone@localhost holds a role, whose privileges the freeze does not revoke",
		}},
		{name: "no Keystone account", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["entries"] = ""
		}, want: []string{"FAIL: db.brownfield:3307: no account keystone exists"}},
		{
			name: "every node is checked", method: "Replication", nodes: "db-0:3306,db-1:3306",
			mutate: func(f map[string]map[string]string) {
				f["db-0"] = healthyMoveSource()
				f["db-1"] = map[string]string{"admin-grants.fail": "ERROR 1045 (28000): Access denied\n"}
			}, want: []string{"FAIL: db-1:3306: the admin account cannot connect"},
		},
		{
			name: "a Galera node per node", method: "Replication", nodes: "db-0:3306,db-1:3306",
			mutate: func(f map[string]map[string]string) {
				f["db-0"] = healthyMoveSource()
				f["db-1"] = healthyMoveSource()
				f["db-1"]["variables"] = "binlog_format\tROW\nlog_bin\tON\nserver_id\t2\nwsrep_on\tON\n" +
					"wsrep_gtid_mode\tON\nlog_slave_updates\tOFF\n"
			}, want: []string{
				"FAIL: db-1:3306: log_slave_updates is OFF; a Galera source needs log_slave_updates=ON",
			},
		},
		{name: "a database grant by pattern", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["pattern-grants"] = "keystone%\n%\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: keystone@% holds a database grant by pattern that covers keystone " +
				"(keystone%,%), which the freeze does not revoke",
		}},
		{name: "a Galera cluster behind one address", method: "DumpRestore", mutate: func(f map[string]map[string]string) {
			f[node]["cluster-size"] = "wsrep_cluster_size\t3\n"
			f[node]["gcomm-uuid"] = "wsrep_gcomm_uuid\tuuid-0\n"
		}, want: []string{
			"FAIL: db.brownfield:3307: it is a node of a Galera cluster of 3 nodes and source.nodes reaches 1 of them; " +
				"list the host:port of every node, so the freeze ends the sessions on each",
		}},
		{
			name: "a Galera cluster with every node listed", method: "Replication", nodes: "db-0:3306,db-1:3306,db-2:3306",
			mutate: func(f map[string]map[string]string) {
				for i, h := range []string{"db-0", "db-1", "db-2"} {
					f[h] = healthyMoveSource()
					f[h]["variables"] = "binlog_format\tROW\nlog_bin\tON\nserver_id\t1\nwsrep_on\tON\n" +
						"wsrep_gtid_mode\tON\nlog_slave_updates\tON\n"
					f[h]["cluster-size"] = "wsrep_cluster_size\t3\n"
					f[h]["gcomm-uuid"] = "wsrep_gcomm_uuid\tuuid-" + strconv.Itoa(i) + "\n"
				}
			},
		},
		{
			// The virtual address reaches db-0 again, so db-2 stays unlisted.
			name: "a Galera node reached twice", method: "DumpRestore", nodes: "db-vip:3306,db-0:3306,db-1:3306",
			mutate: func(f map[string]map[string]string) {
				for h, uuid := range map[string]string{"db-vip": "uuid-0", "db-0": "uuid-0", "db-1": "uuid-1"} {
					f[h] = healthyMoveSource()
					f[h]["cluster-size"] = "wsrep_cluster_size\t3\n"
					f[h]["gcomm-uuid"] = "wsrep_gcomm_uuid\t" + uuid + "\n"
				}
			}, want: []string{
				"FAIL: db-vip:3306: it is a node of a Galera cluster of 3 nodes and source.nodes reaches 2 of them; " +
					"list the host:port of every node, so the freeze ends the sessions on each",
				"FAIL: db-0:3306: it is a node of a Galera cluster of 3 nodes and source.nodes reaches 2 of them; " +
					"list the host:port of every node, so the freeze ends the sessions on each",
				"FAIL: db-1:3306: it is a node of a Galera cluster of 3 nodes and source.nodes reaches 2 of them; " +
					"list the host:port of every node, so the freeze ends the sessions on each",
			},
		},
		{
			// The virtual address balances connections over db-2 and db-0, so its
			// first answer would count db-2, which no listed address pins.
			name: "an address that balances connections", method: "DumpRestore", nodes: "db-vip:3306,db-0:3306,db-1:3306",
			mutate: func(f map[string]map[string]string) {
				for _, h := range []string{"db-vip", "db-0", "db-1"} {
					f[h] = healthyMoveSource()
					f[h]["cluster-size"] = "wsrep_cluster_size\t3\n"
				}
				f["db-0"]["gcomm-uuid"] = "wsrep_gcomm_uuid\tuuid-0\n"
				f["db-1"]["gcomm-uuid"] = "wsrep_gcomm_uuid\tuuid-1\n"
				f["db-vip"]["gcomm-uuid.turns"] = "wsrep_gcomm_uuid\tuuid-2\nwsrep_gcomm_uuid\tuuid-0\n"
			}, want: []string{
				"FAIL: db-vip:3306: it answers from more than one Galera member (uuid-2, then uuid-0); list the " +
					"host:port of each node instead, so the freeze reads and ends the sessions on one node per address",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			env := moveScriptEnv(tc.method)
			delete(env, "KEYSTONE_DB_PASSWORD")
			if tc.nodes != "" {
				env["SOURCE_NODES"] = tc.nodes
			}
			fixtures := map[string]map[string]string{node: healthyMoveSource()}
			if tc.mutate != nil {
				tc.mutate(fixtures)
			}
			run := runMoveScript(t, databaseMovePrereqScript, env, fixtures, "")
			g.Expect(failLines(run.output)).To(Equal(tc.want), run.output)
			if len(tc.want) == 0 {
				g.Expect(run.exit).To(BeZero(), run.output)
				g.Expect(run.output).To(ContainSubstring("the prerequisites check passed on " + env["SOURCE_NODES"]))
			} else {
				g.Expect(run.exit).To(Equal(1), run.output)
				g.Expect(run.output).To(ContainSubstring("found " + strconv.Itoa(len(tc.want)) + " finding(s)"))
			}
			if tc.method == "DumpRestore" {
				g.Expect(run.argv).NotTo(ContainSubstring("SHOW GLOBAL VARIABLES"))
			}
		})
	}
}

// TestDatabaseMovePrereqScript_UnderscoreInTheDatabaseName pins the grant
// match on a database name with an underscore: a grant shown with the
// underscore escaped and one shown without both count as the grant on the
// database, and a grant on a name whose underscore is another character does
// not.
func TestDatabaseMovePrereqScript_UnderscoreInTheDatabaseName(t *testing.T) {
	const node = "db.brownfield"
	for _, tc := range []struct {
		name  string
		grant string
		want  []string
	}{
		{name: "escaped", grant: "GRANT ALL PRIVILEGES ON `keystone\\_db`.* TO `keystone`@`%`\n"},
		{name: "unescaped", grant: "GRANT ALL PRIVILEGES ON `keystone_db`.* TO `keystone`@`%`\n"},
		{
			name: "another character", grant: "GRANT ALL PRIVILEGES ON `keystoneXdb`.* TO `keystone`@`%`\n",
			want: []string{"FAIL: db.brownfield:3307: keystone@% does not hold exactly ALL PRIVILEGES on keystone_db"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			env := moveScriptEnv("DumpRestore")
			delete(env, "KEYSTONE_DB_PASSWORD")
			env["SOURCE_DATABASE"] = "keystone_db"
			f := healthyMoveSource()
			f["grants-keystone@%"] = "GRANT USAGE ON *.* TO `keystone`@`%`\n" + tc.grant
			run := runMoveScript(t, databaseMovePrereqScript, env, map[string]map[string]string{node: f}, "")
			g.Expect(failLines(run.output)).To(Equal(tc.want), run.output)
			g.Expect(run.exit).To(Equal(min(len(tc.want), 1)), run.output)
		})
	}
}

// TestDatabaseMoveSeedScript pins the seed: it drops the target database, pipes
// the dump without its CHANGE MASTER line, and for Replication checks the
// options of every target pod first and starts the channel from the dump's
// GTID position without TLS, restricted to the database, with the admin
// password escaped inside piped SQL.
func TestDatabaseMoveSeedScript(t *testing.T) {
	t.Run("Replication", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveSeedScript, moveScriptEnv("Replication"), nil, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.output).To(ContainSubstring("every pod of takeover-mariadb runs with the options of a move target"))
		g.Expect(run.argv).To(ContainSubstring("--master-data=1 --gtid --databases keystone"))
		g.Expect(run.stdin).To(HavePrefix("DROP DATABASE IF EXISTS `keystone`\nCREATE TABLE t (id int);\n"))
		g.Expect(run.stdin).NotTo(ContainSubstring("CHANGE MASTER TO "))
		g.Expect(run.stdin).To(ContainSubstring("CHANGE MASTER 'keystone-move' TO master_host='db.brownfield', " +
			`master_port=3307, master_user='c5c3_move', master_password='adm''in\\pa$s"x', ` +
			"master_use_gtid=slave_pos, master_ssl=0;\n" +
			"SET GLOBAL `keystone-move`.replicate_do_db='keystone';\nSTART SLAVE 'keystone-move';\n"))
	})
	t.Run("Replication from a source with TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveSeedScript, withSourceTLS(moveScriptEnv("Replication"), true), nil, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.stdin).To(ContainSubstring("master_use_gtid=slave_pos, master_ssl=1, "+
			"master_ssl_ca='"+builderpki.CACertPath+"', master_ssl_verify_server_cert=1;\n"),
			"the channel reads the bundle where the mariadb-operator mounts it")
		g.Expect(run.stdin).NotTo(ContainSubstring("master_ssl_cert="), "the channel presents no client certificate")
		g.Expect(run.stdin).NotTo(ContainSubstring("master_ssl=0"))
	})
	t.Run("Replication into a target without TLS", func(t *testing.T) {
		env := moveScriptEnv("Replication")
		delete(env, "TARGET_CA")
		run := runMoveScript(t, databaseMoveSeedScript, env, nil, "")
		NewWithT(t).Expect(run.exit).To(BeZero(), run.output)
	})
	t.Run("DumpRestore", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveSeedScript, moveScriptEnv("DumpRestore"), nil, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.argv).NotTo(ContainSubstring("--master-data"))
		g.Expect(run.argv).NotTo(ContainSubstring("@@server_id"), "DumpRestore starts no channel")
		g.Expect(run.stdin).NotTo(ContainSubstring("CHANGE MASTER"))
	})
	for _, tc := range []struct {
		name, pod, options string
	}{
		{name: "a pod without the server_id of a move target", pod: "0", options: "1\t1\t1\n"},
		{name: "a Galera pod without log_slave_updates", pod: "2", options: "4201\t1\t0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			host := "takeover-mariadb-" + tc.pod + ".takeover-mariadb-internal.default.svc"
			run := runMoveScript(t, databaseMoveSeedScript, moveScriptEnv("Replication"),
				map[string]map[string]string{host: {"target-options": tc.options}}, "")
			g.Expect(run.exit).To(Equal(1), run.output)
			g.Expect(failLines(run.output)).To(ConsistOf(HavePrefix("FAIL: " + host + " runs without the options of a move target")))
			g.Expect(run.stdin).To(BeEmpty(), "nothing is dropped or copied before the check passed")
		})
	}
	t.Run("a second run removes the channel first", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveSeedScript, moveScriptEnv("Replication"), nil, moveChannelRow)
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.output).To(ContainSubstring("removed the channel keystone-move from takeover-mariadb-0"))
	})
}

// TestDatabaseMoveChannelCheckScript pins the channel check: both threads
// running, the database as the only Replicate_Do_DB, a lag of at most 30 s and
// a target that reaches the current source position pass, anything else fails.
// A channel stopped without an error, as a restarted target pod leaves it, gets
// its filter back and starts again. A check that fails on the target's own
// status never contacts the source.
func TestDatabaseMoveChannelCheckScript(t *testing.T) {
	const target = "takeover-mariadb-0.takeover-mariadb-internal.default.svc"
	const wait = "MASTER_GTID_WAIT("
	at := func(host, file, content string) map[string]map[string]string {
		return map[string]map[string]string{host: {file: content}}
	}
	reached := at(target, "gtid-wait", "0\n")
	for _, tc := range []struct {
		name    string
		channel string
		fixture map[string]map[string]string
		want    string
		stdin   string
	}{
		{name: "healthy", channel: moveChannelRow, fixture: reached},
		{
			name: "source built without WSREP", channel: moveChannelRow,
			fixture: map[string]map[string]string{target: {"gtid-wait": "0\n"}, "db.brownfield": {"no-wsrep": ""}},
		},
		{name: "lag at the bound", channel: "keystone-move\tYes\tYes\t30\t0\t0\t\t\tkeystone\n", fixture: reached},
		{name: "absent", want: "FAIL: the channel keystone-move does not exist"},
		{name: "lagging", channel: "keystone-move\tYes\tYes\t31\t0\t0\t\t\tkeystone\n", want: "is not healthy"},
		{
			name: "IO thread stopped", channel: "keystone-move\tNo\tYes\tNULL\t2003\t0\tcannot connect\t\tkeystone\n",
			want: "Last_IO_Error=cannot connect",
		},
		{
			name: "another channel only", channel: "other\tYes\tYes\t0\t0\t0\t\t\tkeystone\n",
			want: "FAIL: the channel keystone-move does not exist",
		},
		{
			name: "filter lost", channel: "keystone-move\tYes\tYes\t0\t0\t0\t\t\t\n",
			want: "FAIL: the channel keystone-move replicates with Replicate_Do_DB='', not keystone",
		},
		{
			name: "stopped by a restart", channel: "keystone-move\tNo\tNo\tNULL\t0\t0\t\t\t\n",
			want:  "FAIL: the channel keystone-move was stopped without an error; it started again, restricted to keystone",
			stdin: "SET GLOBAL `keystone-move`.replicate_do_db='keystone';\nSTART SLAVE 'keystone-move';\n",
		},
		{
			name: "stopped by an error", channel: "keystone-move\tNo\tNo\tNULL\t0\t1146\t\tno table\tkeystone\n",
			want: "Last_SQL_Error=no table",
		},
		{
			name: "target unreachable", channel: moveChannelRow,
			fixture: at(target, "slaves.fail", "ERROR 2002 (HY000): Can't connect\n"),
			want:    "FAIL: cannot read the channels of " + target,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			run := runMoveScript(t, databaseMoveChannelCheckScript, moveScriptEnv("Replication"), tc.fixture, tc.channel)
			g.Expect(run.stdin).To(Equal(tc.stdin), "only a channel stopped without an error is started again")
			if tc.want == "" {
				g.Expect(run.exit).To(BeZero(), run.output)
				g.Expect(run.output).To(ContainSubstring(target + " reached the source position 0-1-208"))
				g.Expect(run.argv).To(ContainSubstring("SELECT " + wait + "'0-1-208', 30)"))
				return
			}
			g.Expect(run.exit).To(Equal(1), run.output)
			g.Expect(run.output).To(ContainSubstring(tc.want))
			g.Expect(run.argv).NotTo(ContainSubstring("-h db.brownfield"), "the check failed before it reads the source")
			g.Expect(run.argv).NotTo(ContainSubstring(wait))
		})
	}

	// The channel's own status is healthy in every case below.
	for _, tc := range []struct {
		name    string
		fixture map[string]map[string]string
		want    string
		waits   bool
	}{
		{
			name: "source position not reached", fixture: at(target, "gtid-wait", "-1\n"), waits: true,
			want: "did not reach the source position 0-1-208 within 30 s; it may follow a node that left its cluster",
		},
		{
			name: "wait without a result", fixture: at(target, "gtid-wait", "NULL\n"), waits: true,
			want: "did not reach the source position 0-1-208 within 30 s; it may follow a node that left its cluster",
		},
		{
			name:    "source node outside the primary component",
			fixture: at("db.brownfield", "source-position.fail", "ERROR 1205 (HY000) at line 1: Lock wait timeout exceeded\n"),
			want:    "FAIL: the source db.brownfield:3307 gives no current position; the channel cannot be checked",
		},
		{
			name:    "source node refuses statements",
			fixture: at("db.brownfield", "source-position.fail", "ERROR 1047 (08S01) at line 1: WSREP has not yet prepared node\n"),
			want:    "FAIL: the source db.brownfield:3307 gives no current position; the channel cannot be checked",
		},
		{
			name:    "source unreachable",
			fixture: at("db.brownfield", "sync-wait.fail", "ERROR 2002 (HY000): Can't connect\n"),
			want:    "FAIL: the source db.brownfield:3307 gives no current position; the channel cannot be checked",
		},
		{
			name: "source without a binary log position", fixture: at("db.brownfield", "source-position", "\n"),
			want: "FAIL: the source db.brownfield:3307 reports no binary log position; the channel cannot be checked",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			run := runMoveScript(t, databaseMoveChannelCheckScript, moveScriptEnv("Replication"), tc.fixture, moveChannelRow)
			g.Expect(run.exit).To(Equal(1), run.output)
			g.Expect(failLines(run.output)).To(ConsistOf(ContainSubstring(tc.want)))
			g.Expect(strings.Contains(run.argv, wait)).To(Equal(tc.waits), run.argv)
			for file, content := range tc.fixture["db.brownfield"] {
				if strings.HasSuffix(file, ".fail") {
					g.Expect(run.output).To(ContainSubstring(content), "the error of the client is in the log of the Job")
				}
			}
		})
	}
}

// TestDatabaseMoveChannelCheckScript_MaxLag pins the lag the channel check
// accepts, and its wait for the source position, to the bound the
// ReadyForCutover message names.
func TestDatabaseMoveChannelCheckScript_MaxLag(t *testing.T) {
	g := NewGomegaWithT(t)
	bound := strconv.Itoa(databaseMoveMaxChannelLagSeconds)
	g.Expect(databaseMoveChannelCheckScript).To(ContainSubstring(`"${s[2]}" -gt ` + bound + ` ]`))
	g.Expect(databaseMoveChannelCheckScript).To(ContainSubstring(`MASTER_GTID_WAIT($(sql_str "$pos"), ` + bound + `)`))
}

// TestDatabaseMoveFreezeScript pins the freeze: every entry of the Keystone
// account loses its writes, a fresh session must get ERROR 1142, and sessions
// from before the revoke are ended on every node: an idle one at once, in the
// statement that checks it, a busy one 30 s after the revoke unless it ended
// on its own, and a session still open 60 s after the revoke fails the freeze.
func TestDatabaseMoveFreezeScript(t *testing.T) {
	source := func() map[string]map[string]string {
		f := healthyMoveSource()
		f["entries"] = "keystone\t%\nkeystone\t10.%\n"
		f["keystone-write.fail"] = "ERROR 1142 (42000) at line 1: DELETE command denied to user 'keystone'\n"
		return map[string]map[string]string{"db.brownfield": f}
	}
	t.Run("freezes and ends the old sessions", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tSleep\t0\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.grants).To(Equal(
			"REVOKE ALL PRIVILEGES ON `keystone`.* FROM 'keystone'@'%'; GRANT SELECT ON `keystone`.* TO 'keystone'@'%'\n" +
				"REVOKE ALL PRIVILEGES ON `keystone`.* FROM 'keystone'@'10.%'; GRANT SELECT ON `keystone`.* TO 'keystone'@'10.%'\n"))
		g.Expect(run.output).To(ContainSubstring("a fresh session of keystone is refused writes"))
		g.Expect(run.killed).To(Equal("db.brownfield 42\n"))
	})
	t.Run("the check and the KILL of a session are one statement", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tSleep\t0\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		// A KILL in a client call of its own reaches a session that Keystone
		// took from its pool after the listing, in the middle of a request.
		g.Expect(run.argv).NotTo(ContainSubstring("-e KILL CONNECTION"))
		g.Expect(run.argv).To(ContainSubstring("--delimiter=// -e BEGIN NOT ATOMIC DECLARE EXIT HANDLER FOR 1094 BEGIN END; " +
			"IF 0 = 1 OR ((SELECT COUNT(*) FROM information_schema.INNODB_TRX t WHERE t.trx_mysql_thread_id = 42) = 0 " +
			"AND (SELECT COUNT(*) FROM information_schema.PROCESSLIST p WHERE p.ID = 42 AND p.COMMAND = 'Sleep' " +
			"AND p.TIME_MS >= 200) = 1) THEN KILL CONNECTION 42; SELECT 42; END IF; END//\n"))
		g.Expect(run.output).To(ContainSubstring("ended session 42 of keystone on db.brownfield:3307"))
	})
	t.Run("a session in use again at its KILL stays until the deadline", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tSleep\t0\n"
		f["db.brownfield"]["processlist.stays"] = ""
		f["db.brownfield"]["kill.in-use"] = ""
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(strings.Count(run.argv, "IF 0 = 1 OR ")).To(BeNumerically(">=", 3),
			"the session is checked on every poll until 30 s after the revoke")
		g.Expect(strings.Count(run.argv, "IF 1 = 1 OR ")).To(Equal(1), "the deadline ends it in any state")
		g.Expect(run.killed).To(Equal("db.brownfield 42\n"))
		g.Expect(strings.Count(run.output, "ended session 42 of keystone")).To(Equal(1))
	})
	t.Run("a session that still writes fails the freeze", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		delete(f["db.brownfield"], "keystone-write.fail")
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("FAIL: a fresh session of keystone still writes to keystone"))
	})
	t.Run("another refusal fails the freeze", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["keystone-write.fail"] = "ERROR 1045 (28000): Access denied\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("did not get ERROR 1142"))
	})
	t.Run("a busy session that ends on its own is not ended", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tQuery\t1\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.killed).To(BeEmpty())
	})
	t.Run("a busy session is ended at the deadline", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tQuery\t1\n"
		f["db.brownfield"]["processlist.stays"] = ""
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.killed).To(Equal("db.brownfield 42\n"))
		g.Expect(strings.Count(run.argv, "SELECT p.ID")).To(BeNumerically(">=", 4),
			"the session is polled until 30 s after the revoke before it is ended")
	})
	t.Run("a session still open 60 s after the revoke fails the freeze", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tSleep\t0\n"
		f["db.brownfield"]["processlist.stays"] = ""
		f["db.brownfield"]["kill.fail"] = "ERROR 1094 (HY000) at line 1: Unknown thread id: 42\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(failLines(run.output)).To(Equal([]string{
			"FAIL: db.brownfield:3307: sessions of keystone are still open 60 s after the revoke",
		}))
		g.Expect(run.output).NotTo(ContainSubstring("ERROR 1094"), "a session that is already gone is fine")
	})
	t.Run("another error of the kill fails the freeze", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db.brownfield"]["processlist"] = "42\tSleep\t0\n"
		f["db.brownfield"]["kill.fail"] = "ERROR 2013 (HY000): Lost connection\n"
		run := runMoveScript(t, databaseMoveFreezeScript, moveScriptEnv("Replication"), f, "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("ERROR 2013 (HY000): Lost connection"))
		g.Expect(run.output).NotTo(ContainSubstring("no session of keystone from before the revoke is left"))
	})
	t.Run("every node, with the markers read before the first poll", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := source()
		f["db-0"] = map[string]string{"processlist": "42\tSleep\t0\n"}
		f["db-1"] = map[string]string{"processlist": "7\tSleep\t0\n"}
		env := moveScriptEnv("Replication")
		env["SOURCE_NODES"] = "db-0:3307,db-1:3307"
		run := runMoveScript(t, databaseMoveFreezeScript, env, f, "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.killed).To(Equal("db-0 42\ndb-1 7\n"))
		lastMarker := strings.LastIndex(run.argv, "SELECT CONNECTION_ID()")
		g.Expect(lastMarker).To(BeNumerically("<", strings.Index(run.argv, "SELECT p.ID")),
			"the marker of every node is read right after the revoke")
	})
}

// TestDatabaseMoveCatchupScript pins the catch-up: it checks the options of
// every target pod and the filter of the channel, waits for the current
// position of the source, compares the rows of both sides, removes the channel
// and checks every target pod; without a channel or a current position, with
// rows that differ or cannot be read, or with a target pod it cannot read, it
// fails, since the catch-up cannot be proven.
func TestDatabaseMoveCatchupScript(t *testing.T) {
	target := func(wait string) map[string]map[string]string {
		return map[string]map[string]string{
			"takeover-mariadb-0.takeover-mariadb-internal.default.svc": {"gtid-wait": wait},
		}
	}
	t.Run("caught up", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), target("0\n"), moveChannelRow)
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.output).To(ContainSubstring("reached 0-1-208"))
		g.Expect(run.argv).To(ContainSubstring(
			"-h db.brownfield -P 3307 -u c5c3_move -N -B -e SET SESSION wsrep_sync_wait = 1; SELECT @@gtid_binlog_pos\n"))
		const rows = " --single-transaction --no-create-info --skip-triggers --compact --order-by-primary keystone\n"
		g.Expect(run.argv).To(ContainSubstring("-h db.brownfield -P 3307 -u c5c3_move" + rows))
		g.Expect(run.argv).To(ContainSubstring("-h takeover-mariadb-0.takeover-mariadb-internal.default.svc -P 3306 -u root" + rows))
		g.Expect(run.output).To(ContainSubstring("no replication channel is left on takeover-mariadb"))
		for i := range 3 {
			g.Expect(run.argv).To(ContainSubstring("-h takeover-mariadb-" + strconv.Itoa(i) + ".takeover-mariadb-internal.default.svc"))
		}
	})
	t.Run("timed out", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), target("-1\n"), moveChannelRow)
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("did not reach 0-1-208 within 120 s"))
		g.Expect(run.output).NotTo(ContainSubstring("removed the channel"))
	})
	for _, tc := range []struct {
		name, host, file, content, want string
	}{
		{
			name: "rows skipped below the position", host: "takeover-mariadb-0.takeover-mariadb-internal.default.svc",
			file: "dump", content: "INSERT INTO `user` VALUES ('a');\n",
			want: "reached 0-1-208, but its rows of keystone differ from the frozen source",
		},
		{
			name: "rows of the source cannot be read", host: "db.brownfield",
			file: "dump.fail", content: "mariadb-dump: Got error: 2013\n", want: "Got error: 2013",
		},
		{
			name: "rows of the target cannot be read", host: "takeover-mariadb-0.takeover-mariadb-internal.default.svc",
			file: "dump.fail", content: "mariadb-dump: Got error: 2013\n", want: "Got error: 2013",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			f := target("0\n")
			if f[tc.host] == nil {
				f[tc.host] = map[string]string{}
			}
			f[tc.host][tc.file] = tc.content
			run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), f, moveChannelRow)
			g.Expect(run.exit).NotTo(BeZero(), run.output)
			g.Expect(run.output).To(ContainSubstring(tc.want))
			g.Expect(run.argv).NotTo(ContainSubstring("STOP SLAVE"), "the channel stays")
		})
	}
	t.Run("channel error", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), target("0\n"),
			"keystone-move\tYes\tNo\tNULL\t0\t1062\t\tduplicate key\tkeystone\n")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("reports errors (Last_IO_Errno Last_SQL_Errno: 0 1062 )"))
	})
	t.Run("no channel", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), target("0\n"), "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("the catch-up cannot be proven"))
	})
	t.Run("filter lost", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), target("0\n"),
			"keystone-move\tYes\tYes\t0\t0\t0\t\t\t\n")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("replicates with Replicate_Do_DB='', not keystone"))
		g.Expect(run.argv).NotTo(ContainSubstring("MASTER_GTID_WAIT"))
	})
	t.Run("a target pod without the options of a move target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		f := target("0\n")
		f["takeover-mariadb-1.takeover-mariadb-internal.default.svc"] = map[string]string{"target-options": "4201\t0\t0\n"}
		run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), f, moveChannelRow)
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("FAIL: takeover-mariadb-1.takeover-mariadb-internal.default.svc " +
			"runs without the options of a move target (server_id=4201 log_bin=0 log_slave_updates=0)"))
		g.Expect(run.argv).NotTo(ContainSubstring("MASTER_GTID_WAIT"))
	})
	for _, tc := range []struct {
		name, file, content, want string
	}{
		{
			name: "source node outside the primary component", file: "source-position.fail",
			content: "ERROR 1205 (HY000) at line 1: Lock wait timeout exceeded\n",
			want:    "FAIL: the source db.brownfield:3307 gives no current position; the catch-up cannot be proven",
		},
		{
			name: "source without a binary log position", file: "source-position", content: "\n",
			want: "FAIL: the source db.brownfield:3307 reports no binary log position; the catch-up cannot be proven",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			f := target("0\n")
			f["db.brownfield"] = map[string]string{tc.file: tc.content}
			run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), f, moveChannelRow)
			g.Expect(run.exit).To(Equal(1), run.output)
			g.Expect(failLines(run.output)).To(ConsistOf(tc.want))
			g.Expect(run.argv).NotTo(ContainSubstring("MASTER_GTID_WAIT"))
			g.Expect(run.argv).NotTo(ContainSubstring("STOP SLAVE"))
		})
	}
	for _, tc := range []struct {
		name, pod string
	}{
		{name: "pod 0 unreachable", pod: "0"},
		{name: "another pod unreachable after the removal", pod: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			host := "takeover-mariadb-" + tc.pod + ".takeover-mariadb-internal.default.svc"
			f := target("0\n")
			if f[host] == nil {
				f[host] = map[string]string{}
			}
			f[host]["slaves.fail"] = "ERROR 2002 (HY000): Can't connect\n"
			run := runMoveScript(t, databaseMoveCatchupScript, moveScriptEnv("Replication"), f, moveChannelRow)
			g.Expect(run.exit).To(Equal(1), run.output)
			g.Expect(run.output).To(ContainSubstring("FAIL: cannot read the channels of " + host))
			g.Expect(run.output).NotTo(ContainSubstring("no replication channel is left"))
		})
	}
}

// TestDatabaseMoveUnfreezeScript pins the unfreeze: every entry gets ALL
// PRIVILEGES back, a missing SELECT grant (ERROR 1141) is fine, any other
// error fails.
func TestDatabaseMoveUnfreezeScript(t *testing.T) {
	source := func(revoke string) map[string]map[string]string {
		f := healthyMoveSource()
		f["entries"] = "keystone\t%\nkeystone\t10.%\n"
		if revoke != "" {
			f["revoke-select.fail"] = revoke
		}
		return map[string]map[string]string{"db.brownfield": f}
	}
	t.Run("unfreezes every entry", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveUnfreezeScript, moveScriptEnv("Replication"), source(""), "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.grants).To(Equal(
			"REVOKE SELECT ON `keystone`.* FROM 'keystone'@'%'\nGRANT ALL PRIVILEGES ON `keystone`.* TO 'keystone'@'%'\n" +
				"REVOKE SELECT ON `keystone`.* FROM 'keystone'@'10.%'\nGRANT ALL PRIVILEGES ON `keystone`.* TO 'keystone'@'10.%'\n"))
	})
	t.Run("a second run passes", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveUnfreezeScript, moveScriptEnv("Replication"),
			source("ERROR 1141 (42000): There is no such grant defined\n"), "")
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(strings.Count(run.grants, "GRANT ALL PRIVILEGES")).To(Equal(2))
	})
	t.Run("another error fails", func(t *testing.T) {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveUnfreezeScript, moveScriptEnv("Replication"),
			source("ERROR 2013 (HY000): Lost connection\n"), "")
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.grants).NotTo(ContainSubstring("GRANT ALL PRIVILEGES"))
	})
}

// TestDatabaseMoveChannelRemoveScript pins the removal for a revert: the
// channel goes, a second run passes, and a target it cannot read fails it.
func TestDatabaseMoveChannelRemoveScript(t *testing.T) {
	for _, channel := range []string{moveChannelRow, ""} {
		g := NewGomegaWithT(t)
		run := runMoveScript(t, databaseMoveChannelRemoveScript, moveScriptEnv("Replication"), nil, channel)
		g.Expect(run.exit).To(BeZero(), run.output)
		g.Expect(run.output).To(ContainSubstring("no replication channel is left on takeover-mariadb"))
		g.Expect(strings.Contains(run.output, "removed the channel")).To(Equal(channel != ""))
	}
	t.Run("target unreachable", func(t *testing.T) {
		g := NewGomegaWithT(t)
		host := "takeover-mariadb-0.takeover-mariadb-internal.default.svc"
		run := runMoveScript(t, databaseMoveChannelRemoveScript, moveScriptEnv("Replication"),
			map[string]map[string]string{host: {"slaves.fail": "ERROR 2002 (HY000): Can't connect\n"}}, moveChannelRow)
		g.Expect(run.exit).To(Equal(1), run.output)
		g.Expect(run.output).To(ContainSubstring("FAIL: cannot read the channels of " + host))
		g.Expect(run.output).NotTo(ContainSubstring("no replication channel is left"))
	})
}
