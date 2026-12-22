#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-migrate.sh and the operator's scripts in
# tests/e2e-brownfield-kolla/kolla/, which it runs in the target (#1952):
#   - a wrong argument and a target.env without its values exit 2 with one
#     ERROR line, before any docker call;
#   - prepare writes the admin level, the override and the account, checks what
#     Kolla-Ansible rendered and what MariaDB runs with, rotates the Fernet
#     keys once at most, and prints no secret;
#   - export-keys stops the rotation before it reads a key;
#   - haproxy-override refuses a backend with TLS until COBALTCORE_PLAINTEXT
#     accepts plain HTTP, and the scripts refuse input they cannot use;
#   - traffic gives cobaltcore requests only after it passed a check, drains the
#     old server after that, and fails when sessions go the wrong way;
#     traffic-back does the same the other way;
#   - stop-keystone and remove disable a unit before its container stops, and
#     a second remove finds nothing to do;
#   - persist leaves cobaltcore as the only server and waits for a token;
#   - preflight returns the exit code of the report;
#   - with three controllers every subcommand does its work on each one, checks
#     each one, and names the one that differs; fail-writer and restore-writer
#     follow the listener mariadb_move; and with one controller none of that
#     happens.
#
# No test reaches a Docker daemon, systemd or the host's /etc. The fake docker
# runs what the script sends to brownfield-kolla-host here, with /etc/kolla and
# /opt/brownfield-kolla moved below $BATS_TEST_TMPDIR/target and the operator's
# scripts taken from the repository. brownfield-kolla-host-2 and -3 have
# target-2 and target-3 beside it. Behind it sit fakes of the containers
# keystone, keystone_fernet, mariadb and haproxy, whose state is files.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_migrate.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

MIGRATE_SH="$PROJECT_ROOT/hack/ci-kolla-migrate.sh"
KOLLA_SCRIPTS="$PROJECT_ROOT/tests/e2e-brownfield-kolla/kolla"
SUBCOMMANDS="preflight prepare export-keys traffic traffic-back stop-keystone remove persist fail-writer restore-writer"
ROOT_PASSWORD="r00tPwFromGenpwd"
KEYSTONE_PASSWORD="k3yst0nePwFromGenpwd"
ADMIN_PASSWORD="adm1nPwFromGenpwd"
MOVE_PASSWORD_VALUE="0123456789abcdef0123456789abcdef"

# ---------------------------------------------------------------------------
# The fake target
# ---------------------------------------------------------------------------

# The body of the docker rule '*'. The files below $STATE hold what the
# target's daemon and containers know:
#   containers  "<name> <state>"
#   volumes     one name per line
#   fernet/     the Fernet repository of the container keystone
#   options     the MariaDB options as "<name> <value>"
#   servers     "<backend> <server> <op state> <check result> <admin state>
#               <current sessions> <session total>" of HAProxy
#   admin       exists while HAProxy's socket has the admin level
#   refuse      exists while HAProxy refuses every change of a server
#   no-stat     exists while HAProxy's show stat lists no server
#   sql         every statement the container mariadb got
#   runtime     every command HAProxy's socket got
#   reconfigure the tags of every kolla-ansible reconfigure
#   other-cfg   exists when this controller renders another keystone.cfg
#   push-stuck  exists when fernet-push.sh does not reach this controller
#   cluster-status, local-state, cluster-size
#               what the MariaDB of this controller reports, else Primary,
#               Synced and 3
# listener, beside the targets, names the one the listener mariadb_move leads
# to, and stays-down exists while it finds no other.
IFS= read -r -d '' FAKE_DOCKER <<'BODY' || true
BASE="${STUB_DIR%/stubs}"
# The target a call comes from: docker inside a target reaches its own daemon.
TARGET="${FAKE_TARGET:-$BASE/target}"
STATE="$TARGET/state"
KOLLA="$TARGET/etc/kolla"

# target_path <path>: a path of docker cp, with the directory of a target in
# place of its name.
target_path() {
  case "$1" in
    brownfield-kolla-host*:*)
      local name="${1%%:*}"
      echo "$BASE/target${name#brownfield-kolla-host}${1#*:}"
      ;;
    *) echo "$1" ;;
  esac
}

no_container() {
  echo "Error response from daemon: No such container: $1" >&2
  exit 1
}

# reconfigure <tags>: what kolla-ansible reconfigure does to the two services
# of every controller, from the configuration of the first.
reconfigure() {
  local config="$KOLLA/config" target state rendered
  echo "$1" >>"$STATE/reconfigure"
  for target in "$BASE"/target "$BASE"/target-[23]; do
    [ -d "$target" ] || continue
    state="$target/state"
    rendered="$target/etc/kolla/haproxy/services.d"
    case ",$1," in
      *,mariadb,*)
        [ ! -f "$config/galera.cnf" ] || awk '$2 == "=" { print $1, $3 }' "$config/galera.cnf" >"$state/options"
        ;;
    esac
    case ",$1," in
      *,loadbalancer,*)
        [ ! -f "$config/haproxy-config/keystone.cfg" ] || cp "$config/haproxy-config/keystone.cfg" "$rendered/keystone.cfg"
        [ ! -e "$state/other-cfg" ] || sed -i.bak 's/inter 2000/inter 9000/' "$rendered/keystone.cfg"
        [ ! -d "$config/haproxy/services.d" ] || cp -R "$config/haproxy/services.d/." "$rendered/"
        rm -f "$state/admin"
        ! grep -q '^haproxy_socket_level_admin: "yes"$' "$KOLLA/globals.yml" || : >"$state/admin"
        awk '$1 == "backend" { backend = $2 }
          $1 == "server" && / disabled/ { print backend, $2, 0, 0, 1, 0, 0 }
          $1 == "server" && !/ disabled/ { print backend, $2, 2, 3, 0, 1, 100 }' \
          "$rendered/keystone.cfg" >"$state/servers"
        ;;
    esac
  done
}

# move_client <client arguments>: the client of c5c3_move, with its statements in
# $sql, at the listener or at a node of its own.
move_client() {
  local host="" port="" arg name node=""
  for arg; do
    case "$arg" in
      -h*) host="${arg#-h}" ;;
      -P*) port="${arg#-P}" ;;
    esac
  done
  if [ "${MYSQL_PWD:-}" != 0123456789abcdef0123456789abcdef ]; then
    echo "ERROR 1045 (28000): Access denied for user 'c5c3_move'@'198.18.0.10'" >&2
    exit 1
  fi
  case "$host:$port" in
    198.18.0.250:3307)
      if [ -e "$BASE/target/etc/kolla/haproxy/services.d/mariadb-move.cfg" ]; then
        node="$(cat "$BASE/listener" 2>/dev/null || echo target)"
        if ! grep -q '^mariadb running$' "$BASE/$node/state/containers"; then
          node=""
          for name in target target-2 target-3; do
            [ ! -e "$BASE/stays-down" ] || break
            ! grep -q '^mariadb running$' "$BASE/$name/state/containers" || { node="$name"; break; }
          done
          [ -z "$node" ] || echo "$node" >"$BASE/listener"
        fi
      fi
      ;;
    198.18.0.10:3306) node=target ;;
    198.18.0.11:3306) node=target-2 ;;
    198.18.0.12:3306) node=target-3 ;;
  esac
  if [ -z "$node" ] || ! grep -q '^mariadb running$' "$BASE/$node/state/containers"; then
    echo "ERROR 2002 (HY000): Can't connect to server on '$host' (111)" >&2
    exit 1
  fi
  node_state() { cat "$BASE/$node/state/$1" 2>/dev/null || echo "$2"; }
  case "$sql" in
    *@@hostname*)
      echo "brownfield-kolla-host${node#target}"
      printf 'wsrep_cluster_status\t%s\n' "$(node_state cluster-status Primary)"
      ;;
    *wsrep_local_state_comment*)
      printf 'wsrep_cluster_size\t%s\n' "$(node_state cluster-size 3)"
      printf 'wsrep_local_state_comment\t%s\n' "$(node_state local-state Synced)"
      ;;
  esac
}

# runtime <command>: the answer of HAProxy's socket.
runtime() {
  echo "$1" >>"$STATE/runtime"
  set -- $1
  case "$1 $2" in
    'show version') echo 2.8.16 ;;
    'show backend') echo '# name'; echo mariadb_back; awk '!seen[$1]++ { print $1 }' "$STATE/servers" ;;
    'show servers')
      if ! grep -q "^$4 " "$STATE/servers"; then
        echo "Can't find backend."
        return
      fi
      echo 1
      echo '# be_id be_name srv_id srv_name srv_addr srv_op_state srv_admin_state srv_uweight srv_iweight srv_time_since_last_change srv_check_status srv_check_result srv_check_health'
      awk -v backend="$4" '$1 == backend { print 3, $1, ++n, $2, "198.18.0.10", $3, $5, 1, 1, 60, 15, $4, 4 }' "$STATE/servers"
      ;;
    'show stat')
      echo '# pxname,svname,qcur,qmax,scur,smax,slim,stot,bin'
      [ ! -e "$STATE/no-stat" ] || return 0
      awk '{ print $1 "," $2 ",0,0," $6 ",9,," $7 ",0" }
        END { print "keystone_internal_back,BACKEND,0,0,0,9,,300,0" }' "$STATE/servers"
      ;;
    'set server')
      if [ ! -e "$STATE/admin" ]; then
        echo 'Permission denied'
        return
      fi
      if [ -e "$STATE/refuse" ]; then
        echo 'No such server.'
        return
      fi
      # The admin state is 1 in maintenance and 8 in drain. A server that
      # leaves maintenance counts as running and still has the result of its
      # last check before the maintenance.
      awk -v backend="${3%/*}" -v server="${3#*/}" -v state="$5" '
        $1 == backend && $2 == server && state == "down" { $3 = 0 }
        $1 == backend && $2 == server && state ~ /^(ready|drain)$/ && $5 == 1 { $3 = 2 }
        $1 == backend && $2 == server && state == "ready" { $5 = 0 }
        $1 == backend && $2 == server && state == "drain" { $5 = 8 }
        $1 == backend && $2 == server && state == "maint" { $3 = 0; $5 = 1 }
        { print }' "$STATE/servers" >"$STATE/servers.new"
      mv "$STATE/servers.new" "$STATE/servers"
      echo
      ;;
    *) echo "Unknown command: '$1'" ;;
  esac
}

case "$1" in
  inspect) echo 198.18.0.2; exit ;;
  cp)
    from="$(target_path "$2")"
    to="$(target_path "$3")"
    # A - is a tar stream on stdout or stdin.
    if [ "$to" = - ]; then
      tar -C "$(dirname "$from")" -cf - "$(basename "$from")"
      exit
    elif [ "$from" = - ]; then
      tar -C "$to" -xpf -
      exit
    fi
    mkdir -p "$(dirname "$to")" && cp -Rp "$from" "$to"
    exit
    ;;
  ps)
    case "$*" in
      *'{{.State}}'*) cat "$STATE/containers" ;;
      'ps -a '*) sed 's/ .*//' "$STATE/containers" ;;
      *) sed -n 's/ running$//p' "$STATE/containers" ;;
    esac
    exit
    ;;
  kill)
    grep -q "^$4 running$" "$STATE/containers" || no_container "$4"
    sed "s/^$4 running\$/$4 exited/" "$STATE/containers" >"$STATE/containers.new"
    mv "$STATE/containers.new" "$STATE/containers"
    exit
    ;;
  stop | rm)
    verb="$1"
    shift
    [ "$1" != -f ] || shift
    for name; do
      grep -q "^$name " "$STATE/containers" || no_container "$name"
      sed -e "/^$name /{" -e "$([ "$verb" = rm ] && echo d || echo 's/ .*/ exited/')" -e '}' \
        "$STATE/containers" >"$STATE/containers.new"
      mv "$STATE/containers.new" "$STATE/containers"
      echo "$name"
    done
    exit
    ;;
  volume)
    case "$2" in
      ls) cat "$STATE/volumes" ;;
      inspect) echo "$STATE/fernet" ;;
      rm)
        grep -vx "$3" "$STATE/volumes" >"$STATE/volumes.new"
        mv "$STATE/volumes.new" "$STATE/volumes"
        ;;
    esac
    exit
    ;;
  exec) shift ;;
  *) echo "fake docker: $*" >&2; exit 98 ;;
esac

# docker exec passes no variable of the caller's environment but the ones -e
# names.
passed=" "
while :; do
  case "$1" in
    -i) shift ;;
    -u) shift 2 ;;
    -e)
      case "$2" in
        PATH=*) ;;
        *=*) export "$2" ;;
        *) passed="$passed$2 " ;;
      esac
      shift 2
      ;;
    *) break ;;
  esac
done
for name in MOVE_PASSWORD KOLLA_ADMIN_PASSWORD MYSQL_PWD; do
  case "$passed" in
    *" $name "*) ;;
    *) unset "$name" ;;
  esac
done
container="$1"
shift

case "$container" in
  brownfield-kolla-host*)
    TARGET="$BASE/target${container#brownfield-kolla-host}"
    export FAKE_TARGET="$TARGET"
    KOLLA="$TARGET/etc/kolla"
    [ -d "$TARGET" ] || no_container "$container"
    container=
    ;;
esac
if [ -z "$container" ]; then
  case "$*" in
    *' kolla-ansible reconfigure --tags '*)
      while [ "$1" != --tags ]; do shift; done
      reconfigure "$2"
      exit
      ;;
  esac
  export KOLLA_CONFIG_DIR="$KOLLA" SYSTEMD_UNIT_DIR="$TARGET/etc/systemd/system"
  n=$#
  while [ "$n" -gt 0 ]; do
    arg="$1"
    shift
    case "$arg" in
      /opt/brownfield-kolla/kolla/*.sh) arg="$REPO/tests/e2e-brownfield-kolla/kolla/${arg##*/}" ;;
      *)
        arg="${arg//\/etc\/kolla/$KOLLA}"
        arg="${arg//\/opt\/brownfield-kolla/$TARGET/opt/brownfield-kolla}"
        ;;
    esac
    set -- "$@" "$arg"
    n=$((n - 1))
  done
  "$@"
  exit
fi

grep -q "^$container running$" "$STATE/containers" || no_container "$container"
case "$container $1" in
  'keystone ls') ls -1 "$STATE/fernet" ;;
  'keystone cat') cat "$STATE/fernet/${2##*/}" ;;
  'keystone sh') cd "$STATE/fernet" && sha256sum [0-9]* ;;
  'keystone_fernet /usr/bin/fernet-rotate.sh')
    [ -e "$STATE/rotation-stuck" ] || echo "rotated-key-content" >"$STATE/fernet/$(ls "$STATE/fernet" | grep -c '^[0-9]')"
    for other in "$BASE"/target-[23]; do
      [ ! -d "$other" ] || [ -e "$other/state/push-stuck" ] || cp "$STATE/fernet/"* "$other/state/fernet/"
    done
    ;;
  'mariadb mariadb')
    sql="$(cat)"
    case "$*" in
      *' -h'*) move_client "$@"; exit ;;
    esac
    printf '%s\n' "$sql" >>"$STATE/sql"
    if [ "${MYSQL_PWD:-}" != r00tPwFromGenpwd ]; then
      echo "ERROR 1045 (28000): Access denied for user 'root'@'localhost'" >&2
      exit 1
    fi
    case "$sql" in
      'SHOW GLOBAL VARIABLES LIKE '*)
        option="${sql#*\'}"
        option="${option%%\'*}"
        printf '%s\t%s\n' "$option" "$(awk -v name="$option" '$1 == name { print $2; found = 1 } END { if (!found) print "OFF" }' "$STATE/options")"
        ;;
    esac
    ;;
  'haproxy sh') [ ! -e "$STATE/no-socat" ] ;;
  'haproxy socat' | 'haproxy python3') runtime "$(cat)" ;;
  *) echo "fake docker exec $container: $*" >&2; exit 98 ;;
esac
BODY

# rendered_keystone_cfg — What Kolla-Ansible renders with one controller and
# separate internal and external addresses.
rendered_keystone_cfg() {
  cat <<'EOF'
frontend keystone_internal_front
    mode http
    option httplog
    bind 198.18.0.250:5000
    default_backend keystone_internal_back
backend keystone_internal_back
    mode http
    balance roundrobin
    option httpchk GET /healthcheck
    server ctl1 198.18.0.10:5000 check inter 2000 rise 2 fall 5
    server ctl2 198.18.0.11:5000 check inter 2000 rise 2 fall 5 backup weight 10

backend keystone_external_back
    mode http
    http-check expect status 200
    server ctl1 198.18.0.10:5000 check fastinter 500 inter 3000 rise 3 fall 4
    http-response del-header Server
backend other_back
    server ctl1 198.18.0.10:9999 check
EOF
}

setup() {
  TARGET="$BATS_TEST_TMPDIR/target"
  STATE="$TARGET/state"
  KOLLA="$TARGET/etc/kolla"
  export REPO="$PROJECT_ROOT"
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KIND_CLUSTER=cobaltcore
  mkdir -p "$STATE/fernet" "$KOLLA/haproxy/services.d" "$KOLLA/keystone-fernet" "$TARGET/etc/systemd/system" \
    "$KOLLA_WORK" "$KOLLA_OUT"
  printf 'KOLLA_VIP=198.18.0.250\nKOLLA_ADMIN_PASSWORD=%s\n' \
    "$ADMIN_PASSWORD" >"$KOLLA_WORK/target.env"
  printf -- '---\nkolla_internal_vip_address: "198.18.0.250"\n' >"$KOLLA/globals.yml"
  printf 'database_password: %s\nkeystone_admin_password: %s\nkeystone_database_password: %s\n' \
    "$ROOT_PASSWORD" "$ADMIN_PASSWORD" "$KEYSTONE_PASSWORD" >"$KOLLA/passwords.yml"
  printf 'export OS_PASSWORD=%s\n' "$ADMIN_PASSWORD" >"$KOLLA/admin-openrc.sh"
  rendered_keystone_cfg >"$KOLLA/haproxy/services.d/keystone.cfg"
  : >"$STATE/options"
  local name
  for name in keystone keystone_fernet keystone_ssh mariadb memcached haproxy keepalived proxysql; do
    echo "$name running" >>"$STATE/containers"
    : >"$TARGET/etc/systemd/system/kolla-$name-container.service"
  done
  printf 'keystone_fernet_tokens\nmariadb\n' >"$STATE/volumes"
  echo "fernet-key-content-0" >"$STATE/fernet/0"
  echo "fernet-key-content-1" >"$STATE/fernet/1"
  echo "fernet-key-content-2" >"$STATE/fernet/2"

  stub_on docker '*' --exec "$FAKE_DOCKER"
  # A server that is down or was never checked gets the result of a new check
  # while the script waits, and one that failed its last check stays down. A
  # server also loses its last session. The session watch sleeps 30 seconds, and only the
  # servers in service get sessions meanwhile.
  stub_on sleep '*' --exec 'for state in "${STUB_DIR%/stubs}"/target*/state; do
    [ -f "$state/servers" ] || continue
    awk -v seconds="$1" -v sick="$([ -e "$state/sick" ] && echo 1)" \
      -v idle="$([ -e "$state/idle" ] && echo 1)" -v leak="$([ -e "$state/leak" ] && echo 1)" \
      -v busy="$([ -e "$state/busy" ] && echo 1)" '\''
      $5 != 1 && $4 != 2 && ($3 == 0 || $4 == 0) { $3 = sick ? 0 : 2; $4 = sick ? 2 : 3 }
      $5 != 0 && !busy { $6 = 0 }
      seconds == 30 && $5 == 0 && !idle { $6 = 1; $7 += 12 }
      seconds == 30 && $5 != 0 && leak { $7 += 2 }
      { print }'\'' "$state/servers" >"$state/servers.new"
    mv "$state/servers.new" "$state/servers"
  done'
  stub_on systemctl '*'
  stub_on systemctl 'cat *' --exec '[ -e "$FAKE_TARGET/etc/systemd/system/$2" ]'
  stub_on systemctl 'start kolla-mariadb-container.service' --exec '
    sed "s/^mariadb .*/mariadb running/" "$FAKE_TARGET/state/containers" >"$FAKE_TARGET/state/containers.new"
    mv "$FAKE_TARGET/state/containers.new" "$FAKE_TARGET/state/containers"'
  stub_on openssl 'rand -hex 16' --out "$MOVE_PASSWORD_VALUE"
  stub_on python3 '*' --rc 97 --err 'tripwire: python3'
  stub_on python3 '-c *urllib.request* http*'
  stub_on python3 '*keystone-preflight.py collect *' --exec 'while [ "$1" != --out ]; do shift; done
    mkdir -p "$2" && echo "{}" >"$2/facts.json"'
  stub_on python3 '*keystone-preflight.py report *' --out 'RESULT: ok (9 mapped, 0 unmapped)'
  stub_clock 10
  local cmd
  for cmd in kubectl curl sudo; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
}

# run_migrate [args…] — Run the script under test with the fakes first on PATH.
run_migrate() {
  run with_stubs bash "$MIGRATE_SH" "$@"
}

# run_override <VARIABLE=value…> — Run haproxy-override.sh with the variables on
# the fake /etc/kolla.
run_override() {
  run with_stubs env KOLLA_CONFIG_DIR="$KOLLA" "$@" bash "$KOLLA_SCRIPTS/haproxy-override.sh"
}

# three_controllers — Add the second and the third controller. They have what
# Kolla-Ansible renders and runs, and not what it keeps on the deployment host.
three_controllers() {
  local n
  for n in 2 3; do
    cp -Rp "$TARGET" "$TARGET-$n"
    rm -f "${TARGET:?}-$n/etc/kolla/admin-openrc.sh" "${TARGET:?}-$n/etc/kolla/globals.yml" \
      "${TARGET:?}-$n/etc/kolla/passwords.yml"
  done
  echo 'KOLLA_CONTROLLERS=3' >>"$KOLLA_WORK/target.env"
}

# failed_writer — Bring three controllers to the state prepare and fail-writer
# leave, and forget the calls they took.
failed_writer() {
  three_controllers
  prepared
  run_migrate fail-writer
  assert_eq "fail-writer exits 0" "0" "$status"
  stub_calls_clear
}

# server_rows — "<backend> <server> <op state> <check result> <admin state>" of
# every server of a Keystone backend.
server_rows() {
  awk '$1 ~ /^keystone_/ { print $1, $2, $3, $4, $5 }' "$STATE/servers"
}

# call_line <extended regular expression> — The line number of the first call
# in calls.log that matches, empty when none does.
call_line() {
  grep -nE -- "$1" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p'
}

# error_lines — The ERROR lines of the last run.
error_lines() {
  grep '^ERROR: ' <<<"$output" || true
}

# mode <path> — The permission bits of a path.
mode() {
  stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"
}

# cobaltcore_lines <file> — The cobaltcore lines of a HAProxy file, without
# their indentation.
cobaltcore_lines() {
  sed -n 's/^ *\(server cobaltcore .*\)$/\1/p' "$1"
}

# prepared — Bring the target to the state prepare leaves, and forget the
# calls it took.
prepared() {
  run_migrate prepare
  assert_eq "prepare exits 0" "0" "$status"
  : >"$STUB_DIR/calls.log"
  : >"$STUB_DIR/calls/docker"
  : >"$STATE/reconfigure"
  local state
  for state in "$TARGET"*/state; do
    : >"$state/runtime"
  done
}

# ---------------------------------------------------------------------------
# Usage and input
# ---------------------------------------------------------------------------

@test "a missing, an unknown and an extra argument exit 2 before any docker call" {
  run_migrate
  assert_eq "no subcommand exits 2" "2" "$status"
  assert_starts_with "and says so" "$output" "ERROR: no subcommand; usage: hack/ci-kolla-migrate.sh preflight|prepare"
  assert_eq "on one line" "1" "$(grep -c '' <<<"$output")"
  run_migrate rollback
  assert_eq "an unknown subcommand exits 2" "2" "$status"
  assert_starts_with "and is named" "$output" "ERROR: unknown subcommand 'rollback'; usage: "
  assert_eq "on one line too" "1" "$(grep -c '' <<<"$output")"
  run_migrate prepare now
  assert_eq "an extra argument exits 2" "2" "$status"
  assert_starts_with "and is refused" "$output" "ERROR: one argument only; usage: "
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "every subcommand needs target.env with the VIP before any docker call" {
  local sub
  for sub in $SUBCOMMANDS; do
    rm -f "${KOLLA_WORK:?}/target.env"
    run_migrate "$sub"
    assert_eq "$sub without target.env exits 2" "2" "$status"
    assert_eq "$sub names the file" \
      "ERROR: $KOLLA_WORK/target.env is missing; run hack/ci-kolla-deploy.sh first" "$output"
    printf 'KOLLA_CONTROLLERS=1\n' >"$KOLLA_WORK/target.env"
    run_migrate "$sub"
    assert_eq "$sub without KOLLA_VIP exits 2" "2" "$status"
    assert_eq "$sub names KOLLA_VIP" "ERROR: $KOLLA_WORK/target.env holds no address in KOLLA_VIP" "$output"
  done
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "target.env is data: a command in it does not run" {
  printf 'KOLLA_VIP=$(touch %s)\n' "$BATS_TEST_TMPDIR/ran" >"$KOLLA_WORK/target.env"
  run_migrate prepare
  assert_eq "exits 2" "2" "$status"
  assert_file_not_exists "$BATS_TEST_TMPDIR/ran"
}

# ---------------------------------------------------------------------------
# prepare
# ---------------------------------------------------------------------------

@test "prepare declares cobaltcore in maintenance and reconfigures once, also on a second run" {
  local run_no override="$KOLLA/config/haproxy-config/keystone.cfg"
  for run_no in first second; do
    : >"$STATE/reconfigure"
    run_migrate prepare
    assert_eq "the $run_no run exits 0" "0" "$status"
    assert_eq "$run_no: one line gives the socket the admin level" 'haproxy_socket_level_admin: "yes"' \
      "$(grep haproxy_socket_level_admin "$KOLLA/globals.yml")"
    assert_eq "$run_no: one cobaltcore line per Keystone backend, with the check options of its last server alone" \
      "server cobaltcore 198.18.0.2:30500 check inter 2000 rise 2 fall 5 disabled
server cobaltcore 198.18.0.2:30500 check fastinter 500 inter 3000 rise 3 fall 4 disabled" "$(cobaltcore_lines "$override")"
    assert_eq "$run_no: nothing else changes" "$(rendered_keystone_cfg)" "$(grep -v cobaltcore "$override")"
    assert_eq "$run_no: one reconfigure for both services" "mariadb,loadbalancer" "$(cat "$STATE/reconfigure")"
    assert_contains "$run_no: the replication options are on" "$output" "wsrep_gtid_mode=ON
log_slave_updates=ON"
    assert_contains "$run_no: HAProxy's socket answers" "$output" "HAProxy 2.8.16 answers on its socket"
  done
  assert_eq "cobaltcore follows the last server of its backend" \
    "    server ctl2 198.18.0.11:5000 check inter 2000 rise 2 fall 5 backup weight 10" \
    "$(grep -B1 -m1 cobaltcore "$override" | sed -n 1p)"
  assert_contains "kolla-ansible runs with the inventory of the deployment" "$(stub_calls docker)" \
    "kolla-ansible reconfigure --tags mariadb,loadbalancer -i /opt/kolla-venv/share/kolla-ansible/ansible/inventory/all-in-one"
}

@test "prepare creates c5c3_move with the grants of the source account" {
  local grants
  run_migrate prepare
  assert_eq "exits 0" "0" "$status"
  assert_eq "the account has the generated password from its first statement on" \
    "CREATE USER IF NOT EXISTS 'c5c3_move'@'%' IDENTIFIED BY '$MOVE_PASSWORD_VALUE';
ALTER USER 'c5c3_move'@'%' IDENTIFIED BY '$MOVE_PASSWORD_VALUE';" "$(grep ' USER ' "$STATE/sql")"
  grants="$(grep "^GRANT .* TO 'c5c3_move'@'%'" "$PROJECT_ROOT/docs/reference/c5c3/controlplane-crd.md")"
  assert_eq "the reference lists three grants" "3" "$(grep -c '' <<<"$grants")"
  assert_eq "and the account gets these" "$grants" "$(grep '^GRANT ' "$STATE/sql")"
}

@test "prepare writes both credential files and prints no secret" {
  local dir file
  run_migrate prepare
  assert_eq "exits 0" "0" "$status"
  assert_eq "Keystone's account" "keystone $KEYSTONE_PASSWORD" \
    "$(cat "$KOLLA_WORK/keystone-db/username") $(cat "$KOLLA_WORK/keystone-db/password")"
  assert_eq "the account of the move" "c5c3_move $MOVE_PASSWORD_VALUE" \
    "$(cat "$KOLLA_WORK/move-admin/username") $(cat "$KOLLA_WORK/move-admin/password")"
  for dir in keystone-db move-admin; do
    assert_eq "$dir is mode 700" "700" "$(mode "$KOLLA_WORK/$dir")"
    for file in username password; do
      assert_eq "$dir/$file is mode 600" "600" "$(mode "$KOLLA_WORK/$dir/$file")"
    done
  done
  for file in "$ROOT_PASSWORD" "$KEYSTONE_PASSWORD" "$ADMIN_PASSWORD" "$MOVE_PASSWORD_VALUE" fernet-key-content; do
    assert_not_contains "the output has no $file" "$output" "$file"
    assert_eq "no command line has $file" "" "$(grep -F "$file" "$STUB_DIR/calls.log" || true)"
  done
}

@test "prepare rotates two Fernet keys once and leaves three alone" {
  run_migrate prepare
  assert_eq "three keys: exits 0" "0" "$status"
  assert_eq "three keys: no rotation" "" "$(stub_calls_matching 'fernet-rotate')"
  rm -f "${STATE:?}/fernet/2"
  run_migrate prepare
  assert_eq "two keys: exits 0" "0" "$status"
  assert_eq "two keys: one rotation, with the PATH of Kolla's crontab" \
    "docker exec -e PATH=/var/lib/kolla/venv/bin:/usr/bin:/bin keystone_fernet /usr/bin/fernet-rotate.sh" \
    "$(stub_calls_matching '^docker exec -e PATH=.*fernet-rotate')"
  assert_eq "and three keys" "3" "$(ls "$STATE/fernet" | grep -c '')"
}

@test "prepare fails when the rotation leaves two keys" {
  rm -f "${STATE:?}/fernet/2"
  : >"$STATE/rotation-stuck"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: the Fernet rotation left 2 keys, want 3" "$(error_lines)"
}

@test "prepare fails without a Keystone backend and leaves no override" {
  rendered_keystone_cfg | sed 's/^backend keystone_/backend identity_/' >"$KOLLA/haproxy/services.d/keystone.cfg"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: no Keystone backend in services.d/keystone.cfg" "$(error_lines)"
  assert_eq "no override is written" "" "$(ls "$KOLLA/config/haproxy-config")"
  assert_file_not_exists "$STATE/reconfigure"
}

@test "prepare fails when a Keystone backend has no server" {
  rendered_keystone_cfg | awk '/^backend/ { external = /external/ } !(external && $1 == "server")' \
    >"$KOLLA/haproxy/services.d/keystone.cfg"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names the backend" \
    "ERROR: the backend keystone_external_back in services.d/keystone.cfg has no server" "$(error_lines)"
}

@test "prepare refuses a Keystone backend with TLS, and COBALTCORE_PLAINTEXT=yes accepts it" {
  local override="$KOLLA/config/haproxy-config/keystone.cfg" value
  rendered_keystone_cfg | sed 's/ backup weight 10$/ ssl verify none&/' >"$KOLLA/haproxy/services.d/keystone.cfg"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names the backend and the variable" \
    "ERROR: the servers of keystone_internal_back use TLS, and cobaltcore would get passwords and tokens in plain HTTP; set COBALTCORE_PLAINTEXT=yes to accept that" \
    "$(error_lines)"
  assert_eq "no override is written" "" "$(ls "$KOLLA/config/haproxy-config")"
  assert_file_not_exists "$STATE/reconfigure"

  for value in "" no; do
    run_override COBALTCORE_BACKEND=198.18.0.2:30500 COBALTCORE_PLAINTEXT="$value"
    assert_eq "'$value' does not accept it" "1" "$status"
  done
  run_override COBALTCORE_BACKEND=198.18.0.2:30500 COBALTCORE_PLAINTEXT=yes
  assert_eq "yes: exits 0" "0" "$status"
  assert_eq "yes: cobaltcore gets the check options and no TLS" \
    "server cobaltcore 198.18.0.2:30500 check inter 2000 rise 2 fall 5 disabled" \
    "$(cobaltcore_lines "$override" | sed -n 1p)"
}

@test "haproxy-override needs an address and a port and writes nothing without them" {
  local value
  for value in "" 198.18.0.2 198.18.0.2: :30500 '198.18.0.2:30500 weight 5' http://198.18.0.2:30500; do
    run_override COBALTCORE_BACKEND="$value"
    assert_eq "'$value' exits 1" "1" "$status"
    assert_eq "'$value': the message" "ERROR: COBALTCORE_BACKEND is not <address>:<port>" "$output"
  done
  assert_file_not_exists "$KOLLA/config/haproxy-config/keystone.cfg"
}

@test "prepare refuses a move password that would leave the SQL string, before any statement" {
  stub_on openssl 'rand -hex 16' --out "x' OR '1"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: MOVE_PASSWORD needs letters, digits, - and _ alone" "$(error_lines)"
  assert_file_not_exists "$STATE/sql"
}

@test "prepare fails without a password it needs from passwords.yml" {
  local name
  for name in database_password keystone_database_password; do
    printf 'database_password: %s\nkeystone_database_password: %s\n' "$ROOT_PASSWORD" "$KEYSTONE_PASSWORD" |
      grep -v "^$name:" >"$KOLLA/passwords.yml"
    run_migrate prepare
    assert_eq "$name: exits 1" "1" "$status"
    assert_eq "$name: the message" "ERROR: passwords.yml holds no $name" "$(error_lines)"
  done
  assert_file_not_exists "$KOLLA_WORK/keystone-db/password"
}

@test "prepare fails when Kolla-Ansible renders something else than the override" {
  # A Jinja comment in the rendered file is gone after the template ran.
  stub_on docker '*kolla-ansible reconfigure *' --exec 'k="${STUB_DIR%/stubs}/target/etc/kolla"
    grep -v "balance roundrobin" "$k/config/haproxy-config/keystone.cfg" >"$k/haproxy/services.d/keystone.cfg"'
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: the rendered keystone.cfg differs from the override" "$(error_lines)"
  assert_contains "and the line that differs" "$output" "-    balance roundrobin"
}

@test "prepare fails when an option of the replication is not ON" {
  local option
  for option in wsrep_gtid_mode log_slave_updates; do
    stub_on docker '*kolla-ansible reconfigure *' --exec "t=\"\${STUB_DIR%/stubs}/target\"
      cp \"\$t/etc/kolla/config/haproxy-config/keystone.cfg\" \"\$t/etc/kolla/haproxy/services.d/keystone.cfg\"
      printf 'wsrep_gtid_mode ON\nlog_slave_updates ON\n' | sed 's/^$option .*/$option OFF/' >\"\$t/state/options\""
    run_migrate prepare
    assert_eq "$option: exits 1" "1" "$status"
    assert_eq "$option: with its message" "ERROR: $option is OFF, want ON" "$(error_lines)"
  done
  assert_not_contains "no account is created" "$(cat "$STATE/sql")" "c5c3_move"
}

@test "prepare fails when kolla-ansible does" {
  stub_on docker '*kolla-ansible reconfigure *' --rc 2 --err 'PLAY RECAP: failed=1'
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: kolla-ansible reconfigure --tags mariadb,loadbalancer failed" "$(error_lines)"
}

# ---------------------------------------------------------------------------
# preflight
# ---------------------------------------------------------------------------

@test "preflight collects in the target and reports on the runner" {
  run_migrate preflight
  assert_eq "exits 0" "0" "$status"
  assert_file_exists "$KOLLA_OUT/preflight/bundle/facts.json"
  assert_contains "collect reads the Keystone container and the crontab" "$(stub_calls python3)" \
    "collect --exec docker exec -i keystone --out $TARGET/opt/brownfield-kolla/preflight --fernet-crontab $KOLLA/keystone-fernet/crontab"
  assert_contains "report judges the bundle against 2026.1" "$(stub_calls python3)" \
    "$PROJECT_ROOT/hack/keystone-preflight.py report --release 2026.1 --out $KOLLA_OUT/preflight/report $KOLLA_OUT/preflight/bundle"
  assert_not_contains "no password is printed" "$output" "$ADMIN_PASSWORD"
}

@test "preflight passes --httpd-conf only when the file exists" {
  run_migrate preflight
  assert_not_contains "without the file" "$(stub_calls python3)" "--httpd-conf"
  mkdir -p "$KOLLA/keystone-httpd"
  : >"$KOLLA/keystone-httpd/httpd-keystone.conf"
  run_migrate preflight
  assert_eq "a second run exits 0" "0" "$status"
  assert_contains "with the file" "$(stub_calls python3)" "--httpd-conf $KOLLA/keystone-httpd/httpd-keystone.conf"
}

@test "preflight returns the exit code of the report" {
  local rc
  for rc in 1 2; do
    stub_on python3 '*keystone-preflight.py report *' --out 'STOP: the release differs' --rc "$rc"
    run_migrate preflight
    assert_eq "report exits $rc" "$rc" "$status"
    assert_contains "and its output is shown" "$output" "STOP: the release differs"
  done
}

@test "a failed collect exits 1 without a report" {
  stub_on python3 '*keystone-preflight.py collect *' --rc 2 --err 'ERROR: OS_AUTH_URL is not set'
  run_migrate preflight
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the line of collect" "ERROR: OS_AUTH_URL is not set" "$(error_lines)"
  assert_eq "no report runs" "" "$(stub_calls_matching 'preflight.py report')"
}

# ---------------------------------------------------------------------------
# export-keys
# ---------------------------------------------------------------------------

@test "export-keys stops the rotation, then brings every key to the runner" {
  local key
  echo "not a key" >"$STATE/fernet/lost+found"
  run_migrate export-keys
  assert_eq "exits 0" "0" "$status"
  assert_eq "the numeric files alone" "0 1 2" "$(ls "$KOLLA_WORK/fernet-keys" | paste -sd' ' -)"
  assert_eq "the directory is mode 700" "700" "$(mode "$KOLLA_WORK/fernet-keys")"
  for key in 0 1 2; do
    assert_eq "key $key is copied" "fernet-key-content-$key" "$(cat "$KOLLA_WORK/fernet-keys/$key")"
    assert_eq "key $key is mode 600" "600" "$(mode "$KOLLA_WORK/fernet-keys/$key")"
  done
  assert_not_contains "no key is printed" "$output" "fernet-key-content"
  assert_file_not_exists "$TARGET/opt/brownfield-kolla/fernet-keys"
  assert_before "the unit is disabled before the container stops" \
    "$(call_line '^systemctl disable --now kolla-keystone_fernet-container.service$')" \
    "$(call_line '^docker stop keystone_fernet$')"
  assert_before "and the container stops before a key is read" \
    "$(call_line '^docker stop keystone_fernet$')" "$(call_line '^docker exec keystone cat ')"
}

@test "a second export-keys replaces the keys of the first" {
  run_migrate export-keys
  rm -f "${STATE:?}/fernet/2"
  run_migrate export-keys
  assert_eq "exits 0" "0" "$status"
  assert_eq "no key of the first export stays" "0 1" "$(ls "$KOLLA_WORK/fernet-keys" | paste -sd' ' -)"
}

@test "export-keys fails on an empty repository" {
  rm -f "${STATE:?}/fernet/0" "${STATE:?}/fernet/1" "${STATE:?}/fernet/2"
  run_migrate export-keys
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: no Fernet key in /etc/keystone/fernet-keys" "$(error_lines)"
}

@test "export-keys reads no key while keystone_fernet does not stop" {
  stub_on docker 'stop keystone_fernet' --rc 1 --err 'Error response from daemon: timeout'
  run_migrate export-keys
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: the container keystone_fernet does not stop" "$(error_lines)"
  assert_eq "no key is read" "" "$(stub_calls_matching 'docker exec keystone (ls|cat)')"
}

# ---------------------------------------------------------------------------
# traffic
# ---------------------------------------------------------------------------

@test "traffic gives cobaltcore requests after a passed check, then drains every other server" {
  prepared
  run_migrate traffic
  assert_eq "exits 0" "0" "$status"
  assert_eq "cobaltcore is checked in drain, gets the requests, and the others leave, in every Keystone backend" \
    "set server keystone_internal_back/cobaltcore state drain
set server keystone_internal_back/cobaltcore health down
set server keystone_external_back/cobaltcore state drain
set server keystone_external_back/cobaltcore health down
set server keystone_internal_back/cobaltcore state ready
set server keystone_external_back/cobaltcore state ready
set server keystone_internal_back/ctl1 state drain
set server keystone_internal_back/ctl2 state drain
set server keystone_external_back/ctl1 state drain" "$(grep '^set ' "$STATE/runtime")"
  assert_eq "cobaltcore is in service with a passed check, the others are in drain" \
    "keystone_internal_back ctl1 2 3 8
keystone_internal_back ctl2 2 3 8
keystone_internal_back cobaltcore 2 3 0
keystone_external_back ctl1 2 3 8
keystone_external_back cobaltcore 2 3 0" "$(server_rows)"
  assert_eq "without a session" "0" "$(awk '$2 ~ /^ctl/ && $1 ~ /^keystone_/ { sum += $6 } END { print sum }' "$STATE/servers")"
  assert_contains "the watch saw cobaltcore grow" "$output" "cobaltcore: 12 new sessions in 30 s"
  assert_contains "and the old server stand still" "$output" "ctl1: 0 new sessions in 30 s"
  assert_before "the NodePort answers the target before the first change" \
    "$(call_line '^python3 -c .*http://198.18.0.2:30500/healthcheck$')" "$(call_line 'traffic-move.sh$')"
}

@test "a second traffic takes no request away from cobaltcore" {
  prepared
  run_migrate traffic
  : >"$STATE/runtime"
  run_migrate traffic
  assert_eq "exits 0" "0" "$status"
  assert_eq "cobaltcore stays in service" "" \
    "$(grep -E '^set server [^ ]+/cobaltcore state (drain|maint)$' "$STATE/runtime" || true)"
  # Now its checks fail. HAProxy takes it back once they pass again.
  awk '$2 == "cobaltcore" { $3 = 0; $4 = 2 } { print }' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  run_migrate traffic
  assert_eq "cobaltcore is down: exits 1" "1" "$status"
  assert_eq "cobaltcore is down: it goes into no maintenance" "keystone_internal_back cobaltcore 0 2 0
keystone_external_back cobaltcore 0 2 0" "$(server_rows | grep cobaltcore)"
}

@test "traffic-back returns the requests to the Kolla-Ansible servers and cobaltcore to maintenance" {
  prepared
  run_migrate traffic
  : >"$STATE/runtime"
  run_migrate traffic-back
  assert_eq "exits 0" "0" "$status"
  assert_eq "every old server is ready before cobaltcore leaves" \
    "set server keystone_internal_back/ctl1 state ready
set server keystone_internal_back/ctl2 state ready
set server keystone_external_back/ctl1 state ready
set server keystone_internal_back/cobaltcore state maint
set server keystone_external_back/cobaltcore state maint" "$(grep '^set ' "$STATE/runtime")"
  assert_contains "the watch saw the old server grow" "$output" "ctl1: 12 new sessions in 30 s"
  assert_contains "and cobaltcore stand still" "$output" "cobaltcore: 0 new sessions in 30 s"
  run_migrate traffic
  assert_eq "traffic moves the requests again" "0" "$status"
  assert_contains "to cobaltcore" "$output" "cobaltcore: 12 new sessions in 30 s"
}

@test "traffic-back leaves the requests at cobaltcore while no Kolla-Ansible server is up" {
  prepared
  run_migrate traffic
  local rows
  awk '$2 ~ /^ctl/ { $3 = 0; $4 = 2 } { print }' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  rows="$(server_rows)"
  run_migrate traffic-back
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the last states" \
    "ERROR: no server of keystone_internal_back is up after 120 s: ctl1 has srv_op_state 0 and srv_check_result 2, ctl2 has srv_op_state 0 and srv_check_result 2" \
    "$(error_lines)"
  assert_eq "no server changes" "$rows" "$(server_rows)"

  # One controller that answers is enough.
  awk '$2 == "ctl1" { $3 = 2; $4 = 3 } { print }' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  run_migrate traffic-back
  assert_eq "one controller is up: exits 0" "0" "$status"
}

@test "a Kolla-Ansible server in maintenance stays there both ways" {
  prepared
  local subcommand
  awk '$2 == "ctl2" { $3 = 0; $5 = 1 } { print }' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  for subcommand in traffic traffic-back; do
    run_migrate "$subcommand"
    assert_eq "$subcommand: exits 0" "0" "$status"
    assert_contains "$subcommand: names the server" "$output" "keystone_internal_back/ctl2 stays in maintenance"
    assert_eq "$subcommand: changes nothing at it" "keystone_internal_back ctl2 0 3 1" "$(server_rows | grep ctl2)"
  done

  run_migrate traffic
  awk '$2 == "ctl1" { $3 = 0; $5 = 1 } { print }' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  local rows
  rows="$(server_rows)"
  run_migrate traffic-back
  assert_eq "every one in maintenance: exits 1" "1" "$status"
  assert_contains "every one in maintenance: names each" "$output" "keystone_internal_back/ctl1 stays in maintenance"
  assert_eq "every one in maintenance: says so" \
    "ERROR: keystone_internal_back has no server to move the requests to" "$(error_lines)"
  assert_eq "every one in maintenance: cobaltcore keeps the requests" "$rows" "$(server_rows)"
}

@test "traffic-back fails when sessions go the wrong way" {
  prepared
  run_migrate traffic
  : >"$STATE/leak"
  run_migrate traffic-back
  assert_eq "a session on cobaltcore exits 1" "1" "$status"
  assert_eq "and names it" "ERROR: cobaltcore took 2 new sessions after the move" "$(error_lines)"
  mv "$STATE/leak" "$STATE/idle"
  run_migrate traffic-back
  assert_eq "no session on the old servers exits 1" "1" "$status"
  assert_eq "and says so" "ERROR: kolla took no session within 30 s" "$(error_lines)"
}

@test "traffic works without socat in the container haproxy" {
  prepared
  : >"$STATE/no-socat"
  run_migrate traffic
  assert_eq "exits 0" "0" "$status"
  assert_eq "no socat runs" "" "$(stub_calls_matching '^docker exec .*haproxy socat')"
}

@test "traffic names haproxy_socket_level_admin when the socket refuses a change" {
  prepared
  rm -f "${STATE:?}/admin"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_contains "the message names the option" "$(error_lines)" "haproxy_socket_level_admin"
  assert_eq "one line" "1" "$(error_lines | grep -c '')"
}

@test "traffic drains nothing while cobaltcore is down" {
  prepared
  : >"$STATE/sick"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the last state" \
    "ERROR: no server of keystone_internal_back is up after 120 s: cobaltcore has srv_op_state 0 and srv_check_result 2" \
    "$(error_lines)"
  assert_eq "cobaltcore never got a request and is back in maintenance, the others stay in service" \
    "set server keystone_internal_back/cobaltcore state drain
set server keystone_internal_back/cobaltcore health down
set server keystone_external_back/cobaltcore state drain
set server keystone_external_back/cobaltcore health down
set server keystone_internal_back/cobaltcore state maint
set server keystone_external_back/cobaltcore state maint" "$(grep '^set ' "$STATE/runtime")"
}

@test "traffic after traffic-back waits for a new check of cobaltcore" {
  prepared
  run_migrate traffic
  run_migrate traffic-back
  assert_eq "HAProxy still has the passed check of the first move" "keystone_internal_back cobaltcore 0 3 1
keystone_external_back cobaltcore 0 3 1" "$(server_rows | grep cobaltcore)"
  # cobaltcore goes away while its maintenance pauses the checks.
  : >"$STATE/sick"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the result of the new check" \
    "ERROR: no server of keystone_internal_back is up after 120 s: cobaltcore has srv_op_state 0 and srv_check_result 2" \
    "$(error_lines)"
  assert_eq "the Kolla-Ansible servers keep the requests, and cobaltcore is back in maintenance" \
    "keystone_internal_back ctl1 2 3 0
keystone_internal_back ctl2 2 3 0
keystone_internal_back cobaltcore 0 2 1
keystone_external_back ctl1 2 3 0
keystone_external_back cobaltcore 0 2 1" "$(server_rows)"
}

@test "traffic fails while a drained server keeps its sessions" {
  prepared
  : >"$STATE/busy"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names the servers" \
    "ERROR: a server of keystone_internal_back still has sessions after 120 s in drain: ctl1 1, ctl2 1" "$(error_lines)"
}

@test "traffic fails without the backend keystone_internal_back" {
  prepared
  stub_on docker 'exec -i -u root haproxy socat *' --out ''
  run_migrate traffic
  assert_eq "an empty answer exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: no backend keystone_internal_back" "$(error_lines)"
  stub_on docker 'exec -i -u root haproxy socat *' --out "Can't find backend."
  run_migrate traffic
  assert_eq "an unknown backend exits 1" "1" "$status"
  assert_eq "with the same message" "ERROR: no backend keystone_internal_back" "$(error_lines)"
}

@test "traffic treats any answer to set server as a failure" {
  prepared
  : >"$STATE/refuse"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with HAProxy's text" \
    "ERROR: set server keystone_internal_back/cobaltcore state drain: No such server." "$(error_lines)"
}

@test "traffic fails at once when HAProxy has no server cobaltcore" {
  prepared
  sed '/ cobaltcore /d' "$STATE/servers" >"$STATE/servers.new"
  mv "$STATE/servers.new" "$STATE/servers"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: keystone_internal_back has no server to move the requests to" "$(error_lines)"
  assert_not_contains "no server changes" "$(cat "$STATE/runtime")" "set server"
}

@test "traffic changes no server while the NodePort does not answer the target" {
  prepared
  stub_on python3 '-c *urllib.request* http*' --rc 1 --err 'Traceback (most recent call last):
urllib.error.URLError: <urlopen error [Errno 111] Connection refused>'
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the address and the last error" \
    "ERROR: http://198.18.0.2:30500/healthcheck does not answer the target within 60 s: urllib.error.URLError: <urlopen error [Errno 111] Connection refused>" \
    "$(error_lines)"
  assert_eq "HAProxy gets no command" "" "$(cat "$STATE/runtime")"
}

@test "traffic fails when sessions go the wrong way" {
  prepared
  : >"$STATE/leak"
  run_migrate traffic
  assert_eq "a session on the old server exits 1" "1" "$status"
  assert_eq "and names it" "ERROR: ctl1 took 2 new sessions after the move" "$(error_lines)"
  prepared
  mv "$STATE/leak" "$STATE/idle"
  run_migrate traffic
  assert_eq "no session on cobaltcore exits 1" "1" "$status"
  assert_eq "and says so" "ERROR: cobaltcore took no session within 30 s" "$(error_lines)"
}

@test "traffic fails when HAProxy counts no session at all" {
  prepared
  : >"$STATE/no-stat"
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "and says so" "ERROR: cobaltcore took no session within 30 s" "$(error_lines)"
}

# ---------------------------------------------------------------------------
# stop-keystone and remove
# ---------------------------------------------------------------------------

@test "stop-keystone disables both units before the containers stop" {
  local name
  run_migrate stop-keystone
  assert_eq "exits 0" "0" "$status"
  for name in keystone keystone_ssh; do
    assert_before "the unit of $name goes first" \
      "$(call_line "^systemctl disable --now kolla-$name-container.service\$")" \
      "$(call_line '^docker stop keystone keystone_ssh$')"
  done
  assert_eq "both have exited, nothing else has" "keystone keystone_ssh" \
    "$(sed -n 's/ exited$//p' "$STATE/containers" | paste -sd' ' -)"
}

@test "stop-keystone fails when a container does not stop" {
  stub_on docker 'stop keystone keystone_ssh' --rc 1 --err 'Error response from daemon: timeout'
  run_migrate stop-keystone
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: a container of the Kolla-Ansible Keystone does not stop" "$(error_lines)"
}

@test "remove deletes the Keystone parts and stops the backing services, and a second run finds nothing" {
  run_migrate remove
  assert_eq "exits 0" "0" "$status"
  assert_eq "what the target runs" "mariadb exited
memcached exited
haproxy running
keepalived running
proxysql running" "$(cat "$STATE/containers")"
  assert_eq "the Fernet volume is gone, the database stays" "mariadb" "$(cat "$STATE/volumes")"
  assert_eq "the units of the Keystone containers are gone" "" \
    "$(ls "$TARGET/etc/systemd/system" | grep keystone || true)"
  assert_before "a unit is disabled before its container is removed" \
    "$(call_line '^systemctl disable --now kolla-keystone-container.service$')" "$(call_line '^docker rm -f keystone$')"
  assert_before "and mariadb's before it stops" \
    "$(call_line '^systemctl disable --now kolla-mariadb-container.service$')" "$(call_line '^docker stop mariadb$')"
  assert_eq "the scripts the guide shows do both" "remove-keystone.sh stop-backing-services.sh" \
    "$(stub_calls docker | sed -n 's|.* bash /opt/brownfield-kolla/kolla/||p' | paste -sd' ' -)"
  : >"$STUB_DIR/calls.log"
  run_migrate remove
  assert_eq "the second run exits 0" "0" "$status"
  assert_eq "and removes nothing" "" "$(stub_calls_matching '^docker (rm|volume rm) ')"
}

@test "remove fails when a part of the Keystone stays" {
  stub_on docker 'rm -f keystone_ssh'
  run_migrate remove
  assert_eq "a container that stays exits 1" "1" "$status"
  assert_eq "and is named" "ERROR: the container keystone_ssh is still there" "$(error_lines)"
  stub_on docker 'rm -f keystone_ssh' --exec 'exit 0'
  sed '/^keystone_ssh /d' "$STATE/containers" >"$STATE/containers.new"
  mv "$STATE/containers.new" "$STATE/containers"
  echo keystone_fernet_tokens >>"$STATE/volumes"
  stub_on docker 'volume rm *'
  run_migrate remove
  assert_eq "a volume that stays exits 1" "1" "$status"
  assert_eq "and is named too" "ERROR: the volume keystone_fernet_tokens is still there" "$(error_lines)"
}

@test "remove fails when a backing service does not stop" {
  stub_on docker 'stop memcached' --rc 1 --err 'Error response from daemon: timeout'
  run_migrate remove
  assert_eq "a container exits 1" "1" "$status"
  assert_eq "and is named" "ERROR: the container memcached does not stop" "$(error_lines)"
  stub_on systemctl 'disable --now kolla-mariadb-container.service' --rc 1
  run_migrate remove
  assert_eq "a unit exits 1" "1" "$status"
  assert_eq "and is named too" "ERROR: the unit kolla-mariadb-container.service does not stop" "$(error_lines)"
}

@test "remove fails when mariadb keeps running" {
  stub_on docker 'stop mariadb'
  run_migrate remove
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its message" "ERROR: the container mariadb has not exited" "$(error_lines)"
}

# ---------------------------------------------------------------------------
# persist
# ---------------------------------------------------------------------------

@test "persist leaves cobaltcore as the only server and waits for a token" {
  local override="$KOLLA/config/haproxy-config/keystone.cfg"
  prepared
  run_migrate traffic
  run_migrate remove
  # HAProxy is away for one request while it restarts.
  stub_on python3 '-c *KOLLA_ADMIN_PASSWORD* http*' --rc 1 --err 'HTTP 503' --times 1
  run_migrate persist
  assert_eq "exits 0" "0" "$status"
  assert_eq "the socket is back at its default level" "" "$(grep haproxy_socket_level_admin "$KOLLA/globals.yml" || true)"
  assert_eq "the servers of the Keystone backends" \
    "server cobaltcore 198.18.0.2:30500 check inter 2000 rise 2 fall 5
server cobaltcore 198.18.0.2:30500 check fastinter 500 inter 3000 rise 3 fall 4" \
    "$(sed -n '/^backend keystone_/,/^backend other_/s/^ *\(server .*\)$/\1/p' "$override")"
  assert_contains "another backend keeps its server" "$(cat "$override")" "    server ctl1 198.18.0.10:9999 check"
  assert_eq "one reconfigure of the load balancer" "loadbalancer" "$(cat "$STATE/reconfigure")"
  # The last line of the call: the program before the URL has many.
  assert_eq "the token came on the second request" "2" "$(stub_calls python3 | grep -c '^ http://198.18.0.250:5000/v3$')"
  assert_contains "from the VIP" "$output" "A token from http://198.18.0.250:5000/v3"
  assert_not_contains "no password is printed" "$output" "$ADMIN_PASSWORD"
  assert_eq "nor on a command line" "" "$(grep -F "$ADMIN_PASSWORD" "$STUB_DIR/calls.log" || true)"
}

@test "persist needs the admin password of target.env before it changes anything" {
  prepared
  printf 'KOLLA_VIP=198.18.0.250\n' >"$KOLLA_WORK/target.env"
  run_migrate persist
  assert_eq "exits 2" "2" "$status"
  assert_eq "with its message" "ERROR: $KOLLA_WORK/target.env holds no KOLLA_ADMIN_PASSWORD" "$output"
  assert_eq "the override keeps the old servers" "3" \
    "$(sed -n '/^backend keystone_/,/^backend other_/p' "$KOLLA/config/haproxy-config/keystone.cfg" | grep -c 'server ctl')"
  assert_eq "no reconfigure runs" "" "$(cat "$STATE/reconfigure")"
}

@test "persist fails when the VIP gives no token within 120 s" {
  prepared
  run_migrate remove
  stub_on python3 '-c *KOLLA_ADMIN_PASSWORD* http*' --rc 1 --err 'HTTP 503'
  run_migrate persist
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the last error" \
    "ERROR: no token from http://198.18.0.250:5000/v3 within 120 s of the reconfigure: HTTP 503" "$(error_lines)"
}

@test "persist fails while the target still has a Keystone container" {
  prepared
  run_migrate persist
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names what it found" \
    "ERROR: the target still has the containers keystone, keystone_fernet, keystone_ssh" "$(error_lines)"
}

@test "persist fails without the server cobaltcore in the override" {
  prepared
  grep -v cobaltcore "$KOLLA/config/haproxy-config/keystone.cfg" >"$KOLLA/override.new"
  mv "$KOLLA/override.new" "$KOLLA/config/haproxy-config/keystone.cfg"
  run_migrate persist
  assert_eq "exits 1" "1" "$status"
  assert_contains "and names the backend" "$(error_lines)" "in the override has no server cobaltcore"
  assert_eq "no reconfigure runs" "" "$(cat "$STATE/reconfigure")"
}

# ---------------------------------------------------------------------------
# One controller and three
# ---------------------------------------------------------------------------

@test "a target.env with any number of controllers but 1 and 3 exits 2 before any docker call" {
  local n
  for n in 0 2 4 three ""; do
    printf 'KOLLA_VIP=198.18.0.250\nKOLLA_CONTROLLERS=%s\n' "$n" \
      >"$KOLLA_WORK/target.env"
    run_migrate prepare
    assert_eq "'$n' exits 2" "2" "$status"
    assert_eq "'$n': the message names the file and the two numbers" \
      "ERROR: $KOLLA_WORK/target.env has KOLLA_CONTROLLERS '$n', want 1 or 3" "$output"
  done
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "one controller gets no listener and no interruption, with and without KOLLA_CONTROLLERS=1" {
  local calls sub
  for sub in preflight prepare export-keys traffic traffic-back stop-keystone remove persist; do
    run_migrate "$sub"
    assert_eq "$sub exits 0" "0" "$status"
  done
  assert_eq "no listener reaches /etc/kolla" "" "$(find "$KOLLA" -name 'mariadb-move*')"
  assert_file_not_exists "$KOLLA_OUT/interruptions.tsv"
  assert_eq "one bundle" "bundle" "$(ls "$KOLLA_OUT/preflight")"
  assert_eq "one set of keys" "fernet-keys keystone-db move-admin target.env" "$(ls "$KOLLA_WORK" | paste -sd' ' -)"
  calls="$(stub_calls docker)"
  assert_not_contains "no call names another controller" "$calls" "brownfield-kolla-host-"
  assert_not_contains "no key is summed" "$calls" "sha256sum"
  assert_contains "the target compares its own two files" "$calls" \
    "exec brownfield-kolla-host diff -u /etc/kolla/config/haproxy-config/keystone.cfg /etc/kolla/haproxy/services.d/keystone.cfg"

  # The count of one written out, and the variable of the job, change nothing.
  rm -rf "${TARGET:?}" "${KOLLA_WORK:?}" "${KOLLA_OUT:?}"
  setup
  stub_calls_clear
  echo 'KOLLA_CONTROLLERS=1' >>"$KOLLA_WORK/target.env"
  for sub in preflight prepare export-keys traffic traffic-back stop-keystone remove persist; do
    KOLLA_CONTROLLERS=3 run_migrate "$sub"
    assert_eq "$sub exits 0 again" "0" "$status"
  done
  assert_eq "the same docker calls" "$calls" "$(stub_calls docker)"
}

@test "fail-writer and restore-writer exit 2 with one controller, before any docker call" {
  local sub
  for sub in fail-writer restore-writer; do
    run_migrate "$sub"
    assert_eq "$sub exits 2" "2" "$status"
    assert_eq "$sub says why" "ERROR: $sub needs three controllers, and $KOLLA_WORK/target.env names one" "$output"
  done
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "three controllers: preflight hands three bundles to one report and leaves no admin-openrc.sh" {
  three_controllers
  run_migrate preflight
  assert_eq "exits 0" "0" "$status"
  assert_contains "the report gets the three" "$(stub_calls python3)" \
    "report --release 2026.1 --out $KOLLA_OUT/preflight/report $KOLLA_OUT/preflight/bundle $KOLLA_OUT/preflight/bundle-2 $KOLLA_OUT/preflight/bundle-3"
  assert_eq "one report" "1" "$(stub_calls python3 | grep -c 'preflight.py report')"
  assert_file_exists "$KOLLA_OUT/preflight/bundle-2/facts.json"
  assert_file_exists "$KOLLA_OUT/preflight/bundle-3/facts.json"
  assert_file_exists "$KOLLA/admin-openrc.sh"
  assert_file_not_exists "$TARGET-2/etc/kolla/admin-openrc.sh"
  assert_file_not_exists "$TARGET-3/etc/kolla/admin-openrc.sh"
  assert_not_contains "no password is printed" "$output" "$ADMIN_PASSWORD"
  assert_eq "nor on a command line" "" "$(grep -F "$ADMIN_PASSWORD" "$STUB_DIR/calls.log" || true)"
}

@test "three controllers: preflight stops when admin-openrc.sh does not reach one" {
  three_controllers
  stub_on docker 'cp - brownfield-kolla-host-3:*' --exec 'cat >/dev/null; exit 1'
  run_migrate preflight
  assert_eq "exits 1" "1" "$status"
  assert_eq "it names the controller" \
    "ERROR: admin-openrc.sh did not reach brownfield-kolla-host-3" "$(error_lines)"
  assert_eq "nothing is collected" "" "$(stub_calls_matching 'preflight.py collect')"
  assert_file_not_exists "$TARGET-2/etc/kolla/admin-openrc.sh"
}

@test "three controllers: a collect that fails on one leaves no admin-openrc.sh either" {
  local n
  three_controllers
  for n in 2 3; do
    stub_on python3 '*keystone-preflight.py collect *' --exec '[ "${FAKE_TARGET##*-}" = '"$n"' ] || {
        while [ "$1" != --out ]; do shift; done
        mkdir -p "$2"; echo "{}" >"$2/facts.json"; exit; }
      [ -e "$FAKE_TARGET/etc/kolla/admin-openrc.sh" ] || echo "no admin-openrc.sh" >&2
      echo "ERROR: OS_AUTH_URL is not set" >&2
      exit 2'
    run_migrate preflight
    assert_eq "controller $n: exits 1" "1" "$status"
    assert_eq "controller $n: with the line of collect" "ERROR: OS_AUTH_URL is not set" "$(error_lines)"
    assert_not_contains "controller $n: it had the file" "$output" "no admin-openrc.sh"
    assert_file_not_exists "$TARGET-2/etc/kolla/admin-openrc.sh"
    assert_file_not_exists "$TARGET-3/etc/kolla/admin-openrc.sh"
  done
  assert_eq "no report runs" "" "$(stub_calls_matching 'preflight.py report')"
}

@test "three controllers: preflight warns about an admin-openrc.sh it cannot remove and cleans the next one" {
  three_controllers
  stub_on docker 'exec brownfield-kolla-host-2 rm -f /etc/kolla/admin-openrc.sh' --rc 1
  run_migrate preflight
  assert_eq "keeps the exit code of the report" "0" "$status"
  assert_contains "names the controller" "$output" "WARNING: admin-openrc.sh is still on brownfield-kolla-host-2"
  assert_file_not_exists "$TARGET-3/etc/kolla/admin-openrc.sh"
}

@test "three controllers: prepare installs the listener with its one reconfigure and checks each controller" {
  local n rendered
  three_controllers
  rm -f "${STATE:?}/fernet/2" "${TARGET:?}-2/state/fernet/2" "${TARGET:?}-3/state/fernet/2"
  run_migrate prepare
  assert_eq "exits 0" "0" "$status"
  assert_eq "one reconfigure for both services" "mariadb,loadbalancer" "$(cat "$STATE/reconfigure")"
  assert_contains "with the inventory of the three" "$(stub_calls docker)" \
    "kolla-ansible reconfigure --tags mariadb,loadbalancer -i /etc/kolla/multinode"
  assert_before "the listener is there before it" \
    "$(call_line 'cp /opt/brownfield-kolla/kolla/mariadb-move.cfg /etc/kolla/config/haproxy/services.d/mariadb-move.cfg$')" \
    "$(call_line 'kolla-ansible reconfigure ')"
  assert_eq "it is the file of the guide" "$(cat "$KOLLA_SCRIPTS/mariadb-move.cfg")" \
    "$(cat "$KOLLA/config/haproxy/services.d/mariadb-move.cfg")"
  for n in "" -2 -3; do
    rendered="$TARGET$n/etc/kolla/haproxy/services.d/keystone.cfg"
    assert_eq "controller $n: cobaltcore is in both backends" "2" "$(grep -c 'server cobaltcore' "$rendered")"
    assert_contains "controller $n: its HAProxy answers" "$output" \
      "HAProxy 2.8.16 answers on its socket on brownfield-kolla-host$n"
  done
  assert_eq "the account is created once" "1" "$(cat "$TARGET"*/state/sql | grep -c '^CREATE USER')"
  assert_contains "the listener is asked" "$output" \
    "The listener at 198.18.0.250:3307 answers with wsrep_cluster_status Primary"
  assert_contains "as c5c3_move, without TLS" "$(stub_calls docker)" \
    "exec -i -e MYSQL_PWD mariadb mariadb -h198.18.0.250 -P3307 -uc5c3_move --skip-ssl"
  assert_eq "one rotation" "1" "$(stub_calls_matching 'docker exec -e PATH=.* keystone_fernet /usr/bin/fernet-rotate.sh$' | grep -vc 'brownfield-kolla-host')"
  assert_contains "the keys are compared" "$output" "Every controller has the same three Fernet keys"
  assert_not_contains "and neither they nor their sums are printed" "$output" "fernet-key-content"
  assert_not_contains "no sum" "$output" "$(sha256sum "$STATE/fernet/0" | cut -d' ' -f1)"
  for n in "$ROOT_PASSWORD" "$KEYSTONE_PASSWORD" "$ADMIN_PASSWORD" "$MOVE_PASSWORD_VALUE"; do
    assert_not_contains "the output has no password" "$output" "$n"
    assert_eq "no command line has one" "" "$(grep -F "$n" "$STUB_DIR/calls.log" || true)"
  done
}

@test "three controllers: prepare names the controller that renders another keystone.cfg" {
  local n
  three_controllers
  for n in "" -2 -3; do
    # The override of the run before came from what the first controller rendered.
    rendered_keystone_cfg >"$KOLLA/haproxy/services.d/keystone.cfg"
    : >"$TARGET$n/state/other-cfg"
    run_migrate prepare
    assert_eq "controller $n: exits 1" "1" "$status"
    assert_eq "controller $n: is named" \
      "ERROR: the rendered keystone.cfg differs from the override on brownfield-kolla-host$n" "$(error_lines)"
    rm -f "${TARGET:?}$n/state/other-cfg"
  done
}

@test "three controllers: prepare fails when the listener has no node in the primary component" {
  three_controllers
  echo non-Primary >"$STATE/cluster-status"
  run_migrate prepare
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names the controller" \
    "ERROR: the listener at 198.18.0.250:3307 has no node with wsrep_cluster_status Primary within 60 s: it answers 'brownfield-kolla-host non-Primary'" \
    "$(error_lines)"
  stub_on docker '*exec -i -e MYSQL_PWD mariadb mariadb -h198.18.0.250 *' --rc 1 \
    --err "ERROR 2002 (HY000): Can't connect to server on '198.18.0.250' (111)"
  run_migrate prepare
  assert_eq "no answer: exits 1" "1" "$status"
  assert_contains "no answer: with the error of the client" "$(error_lines)" \
    "within 60 s: ERROR 2002 (HY000): Can't connect to server on '198.18.0.250' (111)"
}

@test "three controllers: prepare names the controller whose Fernet keys differ after the rotation" {
  local n
  three_controllers
  rm -f "${STATE:?}/fernet/2" "${TARGET:?}-2/state/fernet/2" "${TARGET:?}-3/state/fernet/2"
  : >"$TARGET-3/state/push-stuck"
  run_migrate prepare
  assert_eq "a push that fails: exits 1" "1" "$status"
  assert_eq "a push that fails: the count and the controller" \
    "ERROR: brownfield-kolla-host-3 has 2 Fernet keys, want 3" "$(error_lines)"
  echo "another key" >"$TARGET-3/state/fernet/2"
  run_migrate prepare
  assert_eq "another key: exits 1" "1" "$status"
  assert_eq "another key: the controller" \
    "ERROR: the Fernet keys on brownfield-kolla-host-3 differ from those on brownfield-kolla-host" "$(error_lines)"
  assert_not_contains "and prints none" "$output" "another key"
}

@test "three controllers: prepare and fail-writer append one line each to interruptions.tsv" {
  local name start end
  three_controllers
  # The VIP answers one request, then fails twice: five in a row start again.
  stub_on python3 '-c *KOLLA_ADMIN_PASSWORD* http*' --rc 1 --err 'HTTP 503' --times 2
  stub_on python3 '-c *KOLLA_ADMIN_PASSWORD* http*' --times 1
  run_migrate prepare
  assert_eq "prepare exits 0" "0" "$status"
  assert_eq "one line" "1" "$(grep -c '' "$KOLLA_OUT/interruptions.tsv")"
  IFS="$(printf '\t')" read -r name start end <"$KOLLA_OUT/interruptions.tsv"
  assert_eq "its name" "rolling-restart" "$name"
  assert_eq "the end after the start" "1" "$((end > start))"
  assert_eq "eight requests: one, two that fail, five in a row" "8" \
    "$(stub_calls python3 | grep -c '^ http://198.18.0.250:5000/v3$')"
  assert_eq "one second apart" "7" "$(stub_calls sleep | grep -cx 1)"

  run_migrate fail-writer
  assert_eq "fail-writer exits 0" "0" "$status"
  assert_eq "a second line follows" "rolling-restart writer-failover" \
    "$(cut -f1 "$KOLLA_OUT/interruptions.tsv" | paste -sd' ' -)"
  assert_eq "every line has three fields" "" "$(awk -F '\t' 'NF != 3' "$KOLLA_OUT/interruptions.tsv")"
}

@test "three controllers: no five tokens in a row within 120 s exit 1 without a line" {
  local sub
  three_controllers
  prepared
  rm -f "${KOLLA_OUT:?}/interruptions.tsv"
  stub_on python3 '-c *KOLLA_ADMIN_PASSWORD* http*' --exec 'n="$(cat "$STUB_DIR/state/tokens" 2>/dev/null || echo 0)"
    echo $((n + 1)) >"$STUB_DIR/state/tokens"
    [ $((n % 5)) -ne 4 ] || { echo "HTTP 503" >&2; exit 1; }'
  for sub in prepare fail-writer; do
    run_migrate "$sub"
    assert_eq "$sub exits 1" "1" "$status"
    assert_contains "$sub says so" "$(error_lines)" "ERROR: no 5 tokens in a row from http://198.18.0.250:5000/v3 within 120 s after"
    assert_contains "$sub: with the last error" "$(error_lines)" ": HTTP 503"
  done
  assert_file_not_exists "$KOLLA_OUT/interruptions.tsv"
}

@test "three controllers: prepare and fail-writer need the admin password before they change anything" {
  local sub
  three_controllers
  prepared
  sed -i.bak '/^KOLLA_ADMIN_PASSWORD=/d' "$KOLLA_WORK/target.env"
  for sub in prepare fail-writer; do
    run_migrate "$sub"
    assert_eq "$sub exits 2" "2" "$status"
    assert_eq "$sub says why" "ERROR: $KOLLA_WORK/target.env holds no KOLLA_ADMIN_PASSWORD" "$output"
  done
  assert_eq "no reconfigure runs" "" "$(cat "$STATE/reconfigure")"
  assert_eq "nothing is killed" "" "$(stub_calls_matching 'docker kill')"
}

@test "three controllers: export-keys brings three equal sets to the runner" {
  local n
  three_controllers
  run_migrate export-keys
  assert_eq "exits 0" "0" "$status"
  for n in "" -2 -3; do
    assert_eq "fernet-keys$n" "0 1 2" "$(ls "$KOLLA_WORK/fernet-keys$n" | paste -sd' ' -)"
    assert_eq "fernet-keys$n is mode 700" "700" "$(mode "$KOLLA_WORK/fernet-keys$n")"
    assert_eq "fernet-keys$n/0 is mode 600" "600" "$(mode "$KOLLA_WORK/fernet-keys$n/0")"
    assert_contains "keystone_fernet has stopped on $n" "$(cat "$TARGET$n/state/containers")" "keystone_fernet exited"
  done
  assert_eq "each controller is exported once" "3" "$(stub_calls_matching ' bash /opt/.*/export-keys.sh ' | grep -c .)"
  assert_not_contains "no key is printed" "$output" "fernet-key-content"
}

@test "three controllers: export-keys exports once more when the sets differ" {
  three_controllers
  # The rotation of the third controller pushes its keys after the first set was
  # taken.
  stub_on docker 'stop keystone_fernet' --exec 'base="${STUB_DIR%/stubs}"
    sed "s/^keystone_fernet .*/keystone_fernet exited/" "$FAKE_TARGET/state/containers" >"$FAKE_TARGET/state/containers.new"
    mv "$FAKE_TARGET/state/containers.new" "$FAKE_TARGET/state/containers"
    [ "$FAKE_TARGET" = "$base/target-3" ] && [ ! -e "$base/rotated" ] || exit 0
    : >"$base/rotated"
    for t in target target-2 target-3; do echo rotated-key-content >"$base/$t/state/fernet/3"; done'
  run_migrate export-keys
  assert_eq "a second set that is equal exits 0" "0" "$status"
  assert_contains "it says so" "$output" "The Fernet keys of the controllers differ; exporting them once more"
  assert_eq "each controller is exported twice" "6" "$(stub_calls_matching ' bash /opt/.*/export-keys.sh ' | grep -c .)"
  assert_eq "the runner has the keys of the rotation" "0 1 2 3" "$(ls "$KOLLA_WORK/fernet-keys" | paste -sd' ' -)"
  assert_not_contains "no key is printed" "$output" "key-content"
}

@test "three controllers: export-keys fails when the second sets differ too" {
  local n
  three_controllers
  for n in 2 3; do
    echo "another-key-content" >"$TARGET-$n/state/fernet/1"
    run_migrate export-keys
    assert_eq "controller $n: exits 1" "1" "$status"
    assert_eq "controller $n: with its message" "ERROR: the Fernet keys of the controllers differ" "$(error_lines)"
    assert_not_contains "controller $n: no key is printed" "$output" "key-content"
    cp "$STATE/fernet/1" "$TARGET-$n/state/fernet/1"
  done
  assert_eq "each run exports twice" "12" "$(stub_calls_matching ' bash /opt/.*/export-keys.sh ' | grep -c .)"
}

@test "three controllers: traffic adds up the sessions of the three HAProxies" {
  local n
  three_controllers
  prepared
  # The third controller holds the VIP.
  : >"$STATE/idle"
  : >"$TARGET-2/state/idle"
  run_migrate traffic
  assert_eq "sessions on one HAProxy alone exit 0" "0" "$status"
  assert_contains "the watch saw cobaltcore grow" "$output" "cobaltcore: 12 new sessions in 30 s"
  for n in "" -2 -3; do
    assert_eq "controller $n: the old servers are in drain" "8 8 8" \
      "$(awk '$1 ~ /^keystone_/ && $2 ~ /^ctl/ { print $5 }' "$TARGET$n/state/servers" | paste -sd' ' -)"
  done
  assert_eq "each controller reaches the NodePort first" "3" \
    "$(stub_calls python3 | grep -c 'http://198.18.0.2:30500/healthcheck$')"
  run_migrate traffic-back
  assert_eq "traffic-back exits 0" "0" "$status"
  assert_contains "and sees an old server grow" "$output" "ctl1: 12 new sessions in 30 s"

  run_migrate traffic
  : >"$TARGET-3/state/idle"
  run_migrate traffic
  assert_eq "no session on any HAProxy exits 1" "1" "$status"
  assert_eq "and says so" "ERROR: cobaltcore took no session within 30 s" "$(error_lines)"
}

@test "three controllers: traffic fails when a Kolla-Ansible server on any of them takes a session" {
  local n
  for n in "" -2 -3; do
    rm -rf "${TARGET:?}" "${TARGET:?}-2" "${TARGET:?}-3" "${KOLLA_WORK:?}"
    setup
    three_controllers
    prepared
    : >"$TARGET$n/state/leak"
    run_migrate traffic
    assert_eq "controller $n: exits 1" "1" "$status"
    assert_eq "controller $n: names the server" "ERROR: ctl1 took 2 new sessions after the move" "$(error_lines)"
  done
}

@test "three controllers: traffic names the controller the NodePort does not answer" {
  three_controllers
  prepared
  stub_on python3 '-c *urllib.request* http*' --exec '[ "${FAKE_TARGET##*-}" != 2 ] || { echo "timed out" >&2; exit 1; }'
  run_migrate traffic
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its name" \
    "ERROR: http://198.18.0.2:30500/healthcheck does not answer the target within 60 s on brownfield-kolla-host-2: timed out" \
    "$(error_lines)"
  assert_eq "no HAProxy gets a command" "" "$(cat "$TARGET"*/state/runtime)"
}

@test "three controllers: stop-keystone and remove refuse while one runs keystone_fernet" {
  local n sub before
  three_controllers
  run_migrate export-keys
  for sub in stop-keystone remove; do
    for n in "" -2 -3; do
      sed -i.bak 's/^keystone_fernet .*/keystone_fernet running/' "$TARGET$n/state/containers"
      rm -f "${TARGET:?}$n/state/containers.bak"
      before="$(cat "$TARGET"*/state/containers "$TARGET"*/state/volumes)"
      run_migrate "$sub"
      assert_eq "$sub, controller $n: exits 1" "1" "$status"
      assert_eq "$sub, controller $n: is named" \
        "ERROR: the container keystone_fernet runs on brownfield-kolla-host$n; export-keys stops it" "$(error_lines)"
      assert_eq "$sub, controller $n: no controller changed" "$before" \
        "$(cat "$TARGET"*/state/containers "$TARGET"*/state/volumes)"
      sed -i.bak 's/^keystone_fernet .*/keystone_fernet exited/' "$TARGET$n/state/containers"
    done
  done
}

@test "three controllers: stop-keystone and remove work on each one, and a second remove finds nothing" {
  local n
  three_controllers
  run_migrate export-keys
  run_migrate stop-keystone
  assert_eq "stop-keystone exits 0" "0" "$status"
  for n in "" -2 -3; do
    assert_eq "controller $n: Keystone has exited" "keystone keystone_fernet keystone_ssh" \
      "$(sed -n 's/ exited$//p' "$TARGET$n/state/containers" | paste -sd' ' -)"
  done
  run_migrate remove
  assert_eq "remove exits 0" "0" "$status"
  for n in "" -2 -3; do
    assert_eq "controller $n: what it runs" "mariadb exited
memcached exited
haproxy running
keepalived running
proxysql running" "$(cat "$TARGET$n/state/containers")"
    assert_eq "controller $n: the Fernet volume is gone" "mariadb" "$(cat "$TARGET$n/state/volumes")"
  done
  run_migrate remove
  assert_eq "a second remove exits 0" "0" "$status"
}

@test "three controllers: remove deletes nothing when a key differs from the exported ones" {
  local n
  three_controllers
  run_migrate export-keys
  for n in "" -2 -3; do
    echo "another-key-content" >"$TARGET$n/state/fernet/1"
    run_migrate remove
    assert_eq "controller $n: exits 1" "1" "$status"
    assert_eq "controller $n: is named" \
      "ERROR: the Fernet keys on brownfield-kolla-host$n differ from the exported ones" "$(error_lines)"
    assert_not_contains "controller $n: no key is printed" "$output" "key-content"
    echo "fernet-key-content-1" >"$TARGET$n/state/fernet/1"
  done
  assert_eq "no container and no volume goes" "" "$(stub_calls_matching 'docker (rm|volume rm) ')"
  rm -rf "${KOLLA_WORK:?}/fernet-keys"
  run_migrate remove
  assert_eq "without the export: exits 1" "1" "$status"
  assert_eq "without the export: says so" "ERROR: $KOLLA_WORK/fernet-keys holds no exported key" "$(error_lines)"
}

@test "three controllers: remove names the controller that keeps a part" {
  three_controllers
  run_migrate export-keys
  stub_on docker 'exec brownfield-kolla-host-2 bash /opt/brownfield-kolla/kolla/remove-keystone.sh'
  run_migrate remove
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its name" "ERROR: the container keystone is still there on brownfield-kolla-host-2" "$(error_lines)"
}

@test "three controllers: persist removes the listener from each one" {
  three_controllers
  prepared
  assert_eq "prepare left it in two places on the first and one on the others" "4" \
    "$(find "$TARGET"*/etc/kolla -name mariadb-move.cfg | grep -c .)"
  run_migrate export-keys
  run_migrate remove
  run_migrate persist
  assert_eq "exits 0" "0" "$status"
  assert_eq "no controller has it" "" "$(find "$TARGET"*/etc/kolla -name mariadb-move.cfg)"
  assert_before "it goes before the reconfigure" "$(call_line ' rm -f .*mariadb-move.cfg$')" \
    "$(call_line 'kolla-ansible reconfigure --tags loadbalancer ')"
}

@test "three controllers: persist names the one that still has a Keystone container" {
  three_controllers
  prepared
  run_migrate export-keys
  run_migrate remove
  echo "keystone exited" >>"$TARGET-3/state/containers"
  run_migrate persist
  assert_eq "exits 1" "1" "$status"
  assert_eq "with its name" "ERROR: the target still has the containers keystone on brownfield-kolla-host-3" "$(error_lines)"
}

# ---------------------------------------------------------------------------
# fail-writer and restore-writer
# ---------------------------------------------------------------------------

@test "fail-writer kills MariaDB where the listener leads and stops its unit" {
  local n
  for n in "" -2; do
    rm -rf "${TARGET:?}" "${TARGET:?}-2" "${TARGET:?}-3" "${KOLLA_WORK:?}" "${KOLLA_OUT:?}"
    setup
    three_controllers
    prepared
    echo "target$n" >"$BATS_TEST_TMPDIR/listener"
    stub_calls_clear
    run_migrate fail-writer
    assert_eq "controller $n: exits 0" "0" "$status"
    assert_eq "controller $n: is killed, and no other" \
      "docker exec brownfield-kolla-host$n docker kill -s KILL mariadb" \
      "$(stub_calls_matching '^docker exec .* docker kill ')"
    assert_before "controller $n: its unit stops after the kill" \
      "$(call_line "^docker exec brownfield-kolla-host$n docker kill -s KILL mariadb\$")" \
      "$(call_line "^docker exec brownfield-kolla-host$n systemctl stop kolla-mariadb-container.service\$")"
    assert_eq "controller $n: its name is kept" "brownfield-kolla-host$n" "$(cat "$KOLLA_WORK/failed-writer")"
    assert_eq "controller $n: the seconds are recorded" "1" \
      "$(grep -c "^listener-failover	[0-9][0-9]*\$" "$KOLLA_OUT/migration.tsv")"
    assert_eq "controller $n: the interruption is the last line" "writer-failover" \
      "$(tail -n 1 "$KOLLA_OUT/interruptions.tsv" | cut -f1)"
  done
  assert_eq "no password is on a command line" "" "$(grep -F "$MOVE_PASSWORD_VALUE" "$STUB_DIR/calls.log" || true)"
  assert_not_contains "nor in the output" "$output" "$MOVE_PASSWORD_VALUE"
}

@test "fail-writer kills nothing when the listener does not answer or leads nowhere" {
  three_controllers
  prepared
  echo non-Primary >"$STATE/cluster-status"
  run_migrate fail-writer
  assert_eq "a node outside the primary component: exits 1" "1" "$status"
  assert_eq "a node outside the primary component: is named" \
    "ERROR: the listener at 198.18.0.250:3307 answers 'brownfield-kolla-host non-Primary', want Primary" "$(error_lines)"
  rm -f "${TARGET:?}/etc/kolla/haproxy/services.d/mariadb-move.cfg"
  run_migrate fail-writer
  assert_eq "no listener: exits 1" "1" "$status"
  assert_eq "no listener: says so" "ERROR: the listener at 198.18.0.250:3307 does not answer" "$(error_lines)"
  stub_on docker '*exec -i -e MYSQL_PWD mariadb mariadb -h198.18.0.250 *' --out "db7
wsrep_cluster_status$(printf '\t')Primary"
  run_migrate fail-writer
  assert_eq "another host: exits 1" "1" "$status"
  assert_eq "another host: is named" \
    "ERROR: the listener at 198.18.0.250:3307 leads to 'db7', which is no controller" "$(error_lines)"
  assert_eq "nothing is killed" "" "$(stub_calls_matching 'docker kill')"
  assert_file_not_exists "$KOLLA_WORK/failed-writer"
}

@test "fail-writer fails when no other controller answers within 60 s, and keeps the name" {
  three_controllers
  prepared
  rm -f "${KOLLA_OUT:?}/interruptions.tsv"
  : >"$BATS_TEST_TMPDIR/stays-down"
  run_migrate fail-writer
  assert_eq "exits 1" "1" "$status"
  assert_eq "with the last error" \
    "ERROR: the listener at 198.18.0.250:3307 has no other node with wsrep_cluster_status Primary within 60 s: ERROR 2002 (HY000): Can't connect to server on '198.18.0.250' (111)" \
    "$(error_lines)"
  assert_eq "restore-writer finds the controller" "brownfield-kolla-host" "$(cat "$KOLLA_WORK/failed-writer")"
  assert_file_not_exists "$KOLLA_OUT/interruptions.tsv"

  run_migrate fail-writer
  assert_eq "a second kill exits 2" "2" "$status"
  assert_eq "and asks for the first node back" \
    "ERROR: $KOLLA_WORK/failed-writer still names brownfield-kolla-host; run restore-writer first" "$(error_lines)"
}

@test "fail-writer fails when the other node is not in the primary component" {
  three_controllers
  prepared
  echo non-Primary >"$TARGET-2/state/cluster-status"
  run_migrate fail-writer
  assert_eq "exits 1" "1" "$status"
  assert_contains "with its state" "$(error_lines)" ": it answers 'brownfield-kolla-host-2 non-Primary'"
}

@test "fail-writer and restore-writer keep failed-writer in step with the node when a command fails" {
  three_controllers
  prepared
  stub_on docker 'exec brownfield-kolla-host docker kill -s KILL mariadb' --rc 1 --times 1
  run_migrate fail-writer
  assert_eq "a failed kill: exits 1" "1" "$status"
  assert_eq "a failed kill: says so" \
    "ERROR: the container mariadb on brownfield-kolla-host cannot be killed" "$(error_lines)"
  assert_file_not_exists "$KOLLA_WORK/failed-writer"

  stub_on systemctl 'stop kolla-mariadb-container.service' --rc 1
  run_migrate fail-writer
  assert_eq "a failed stop: exits 1" "1" "$status"
  assert_eq "a failed stop: says so" \
    "ERROR: the unit kolla-mariadb-container.service on brownfield-kolla-host does not stop" "$(error_lines)"
  assert_eq "a failed stop: the name is kept" "brownfield-kolla-host" "$(cat "$KOLLA_WORK/failed-writer")"

  stub_on systemctl 'start kolla-mariadb-container.service' --rc 1
  run_migrate restore-writer
  assert_eq "a failed start: exits 1" "1" "$status"
  assert_eq "a failed start: says so" \
    "ERROR: the unit kolla-mariadb-container.service on brownfield-kolla-host does not start" "$(error_lines)"
  assert_file_exists "$KOLLA_WORK/failed-writer"
}

@test "restore-writer starts the node and requires that the listener stays" {
  failed_writer
  run_migrate restore-writer
  assert_eq "exits 0" "0" "$status"
  assert_contains "the unit starts on the controller that failed" "$(stub_calls docker)" \
    "exec brownfield-kolla-host systemctl start kolla-mariadb-container.service"
  assert_contains "its own node is asked" "$(stub_calls docker)" "mariadb -h198.18.0.10 -P3306 -uc5c3_move"
  assert_contains "the listener stays" "$output" "The listener at 198.18.0.250:3307 still leads to brownfield-kolla-host-2"
  assert_file_not_exists "$KOLLA_WORK/failed-writer"
}

@test "restore-writer fails while the node is not back in the cluster of three" {
  failed_writer
  echo Joining >"$STATE/local-state"
  run_migrate restore-writer
  assert_eq "a node that joins: exits 1" "1" "$status"
  assert_eq "a node that joins: with its state" \
    "ERROR: MariaDB on brownfield-kolla-host is not Synced in a cluster of 3 within 300 s: wsrep_local_state_comment is Joining and wsrep_cluster_size 3" \
    "$(error_lines)"
  rm -f "${STATE:?}/local-state"
  echo 2 >"$STATE/cluster-size"
  run_migrate restore-writer
  assert_eq "a cluster of two: exits 1" "1" "$status"
  assert_contains "a cluster of two: with its size" "$(error_lines)" \
    "wsrep_local_state_comment is Synced and wsrep_cluster_size 2"
  assert_file_exists "$KOLLA_WORK/failed-writer"
  rm -f "${STATE:?}/cluster-size"
  run_migrate restore-writer
  assert_eq "a later run finishes" "0" "$status"
}

@test "restore-writer fails when the listener returns to the restored node" {
  failed_writer
  stub_on systemctl 'start kolla-mariadb-container.service' --exec '
    sed "s/^mariadb .*/mariadb running/" "$FAKE_TARGET/state/containers" >"$FAKE_TARGET/state/containers.new"
    mv "$FAKE_TARGET/state/containers.new" "$FAKE_TARGET/state/containers"
    echo target >"${STUB_DIR%/stubs}/listener"'
  run_migrate restore-writer
  assert_eq "exits 1" "1" "$status"
  assert_eq "and names both" \
    "ERROR: the listener at 198.18.0.250:3307 went from brownfield-kolla-host-2 to brownfield-kolla-host, want the controller that took over from brownfield-kolla-host" \
    "$(error_lines)"
}

@test "restore-writer without failed-writer exits 2 and starts nothing" {
  three_controllers
  prepared
  run_migrate restore-writer
  assert_eq "exits 2" "2" "$status"
  assert_eq "and says so" "ERROR: $KOLLA_WORK/failed-writer is missing; run fail-writer first" "$output"
  assert_eq "no unit starts" "" "$(stub_calls_matching 'systemctl start')"
}

# ---------------------------------------------------------------------------
# mariadb-move.cfg
# ---------------------------------------------------------------------------

@test "mariadb-move.cfg renders one listener whose first node alone is no backup" {
  require_tool python3
  python3 -c 'import jinja2' 2>/dev/null || skip "needs the Python package jinja2"
  run python3 - "$KOLLA_SCRIPTS/mariadb-move.cfg" <<'PY'
import sys
import jinja2

# Ansible renders a template with trim_blocks.
env = jinja2.Environment(trim_blocks=True, undefined=jinja2.StrictUndefined)
hosts = {"ctl%d" % n: "198.18.0.%d" % (9 + n) for n in (1, 2, 3)}
env.filters["kolla_address"] = lambda network, host: hosts[host]


class Facts:
    def __init__(self, name):
        self.hostname = name


with open(sys.argv[1]) as f:
    text = env.from_string(f.read()).render(
        kolla_internal_vip_address="198.18.0.250", mariadb_port=3306,
        groups={"mariadb": list(hosts)},
        hostvars={name: {"ansible_facts": Facts(name)} for name in hosts})
print("\n".join(line for line in text.splitlines() if line and not line.startswith("#")))
PY
  assert_eq "exits 0" "0" "$status"
  assert_eq "the listener" "listen mariadb_move
    mode tcp
    bind 198.18.0.250:3307
    option clitcpka
    option srvtcpka
    timeout client 3600s
    timeout server 3600s
    stick-table type ip size 1
    stick on dst
    default-server check inter 2000 rise 2 fall 3 on-marked-down shutdown-sessions
    server ctl1 198.18.0.10:3306
    server ctl2 198.18.0.11:3306 backup
    server ctl3 198.18.0.12:3306 backup" "$output"
}
