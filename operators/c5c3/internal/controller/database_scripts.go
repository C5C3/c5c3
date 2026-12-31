// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

// databaseTargetScriptPrelude is shared by every script that talks to a managed
// MariaDB as root. The password reaches the clients only as MYSQL_PWD in the
// environment of one command, or inside SQL piped from printf, a builtin; no
// argument and no printed line carries it.
//
// The client verifies the server, chain and host name, against TARGET_CA. Without
// that variable it passes --skip-ssl: a client of MariaDB 11.4 or later fails
// against a server without TLS otherwise.
const databaseTargetScriptPrelude = `set -euo pipefail
bt='` + "`" + `'

tgt_tls=(--skip-ssl)
if [ -n "${TARGET_CA:-}" ]; then
  tgt_tls=("--ssl-ca=$TARGET_CA" --ssl-verify-server-cert)
fi

# sql_str prints $1 as an SQL string literal: backslashes and single quotes
# are doubled. The value reaches sed on stdin, never as an argument.
sql_str() {
  printf "'%s'" "$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/''/g")"
}

# sql_id prints $1 as an SQL identifier: backticks are doubled.
sql_id() {
  printf '%s%s%s' "$bt" "$(printf '%s' "$1" | sed "s/$bt/$bt$bt/g")" "$bt"
}

# tgt_sql HOST ARGS... runs the SQL of ARGS (-e SQL) or of stdin as root on
# the target pod HOST and prints the rows tab-separated.
tgt_sql() {
  local host=$1
  shift
  MYSQL_PWD=$TARGET_ROOT_PASSWORD mariadb "${tgt_tls[@]}" -h "$host" -P 3306 -u root -N -B "$@"
}

# tgt_dump ARGS... runs mariadb-dump as root on TARGET_HOST.
tgt_dump() {
  MYSQL_PWD=$TARGET_ROOT_PASSWORD mariadb-dump "${tgt_tls[@]}" -h "$TARGET_HOST" -P 3306 -u root "$@"
}
`

// databaseVolumeScriptPrelude is shared by every script that reads or writes the
// backup volume. It needs Bash and coreutils alone, because the backup-shifter image
// has nothing else.
//
// The directories and the termination log come from variables that no Job sets, so a
// test can run the scripts in a directory of its own.
const databaseVolumeScriptPrelude = `
set -euo pipefail
LC_ALL=C
dir=${BACKUP_DIR:-` + databaseBackupMountPath + `}
scratch=${SCRATCH_DIR:-/tmp}
log=${TERMINATION_LOG:-/dev/termination-log}

# fail TEXT ends the run with TEXT as its termination message.
fail() {
  printf '%s\n' "$1" >&2
  printf '%s' "${1:0:2000}" >"$log"
  exit 1
}

# tail_of FILE prints the end of the output of a command that failed.
tail_of() {
  tail -c 1000 "$1"
}

is_dump() {
  [[ $1 =~ ^[0-9]{8}T[0-9]{6}Z-(` + databaseDumpReasonScheduled + `|` + databaseDumpReasonPreUpgrade + `|` + databaseDumpReasonSafety + `)\.sql\.gz$ ]]
}

# dumps prints the names of the dumps on the volume, newest first. A name starts
# with the time of its dump, so the names sort by age.
dumps() {
  local path name
  for path in "$dir"/*.sql.gz; do
    name=${path##*/}
    if [ -f "$path" ] && is_dump "$name"; then
      printf '%s\n' "$name"
    fi
  done | LC_ALL=C sort -r
}
`

// databaseLockScript takes the lock on the backup volume and holds it until the
// script ends. The kernel releases it with the process, so a killed run leaves no
// lock behind. A lock file or directory would stay, which is why there is no
// fallback for an image without flock.
const databaseLockScript = `
if ! command -v flock >/dev/null; then
  fail "LockUnavailable: the MariaDB image $IMAGE has no flock, which keeps two runs from working on the backup volume at once"
fi
exec 9>"$dir/.lock"
flock 9
`

// databaseDumpScript writes one dump to the backup volume.
//
// DUMP_SERVICES holds one line per service: its key, its schemas joined by commas,
// and the JSON object that describes it in the header. DUMP_META is the header up to
// that object. The script joins both, because a safety dump leaves out what is
// missing and must not claim it.
//
//   - It deletes leftover *.tmp files, and with RETENTION_DAYS the dumps that are
//     older than that many days before the newest one. The newest dump stays.
//   - It fails with SchemaMissing when a schema of a service is absent or has no
//     table. A safety dump saves what is there and lists only the services that are
//     complete.
//   - It pipes mariadb-dump into <time>-<reason>.sql.gz.tmp, reads the file back, and
//     renames it once the last line is the one mariadb-dump ends a complete dump
//     with. --skip-no-autocommit keeps each table from becoming one transaction,
//     which Galera refuses above wsrep_max_ws_size.
//   - After that it writes each schema of ORDER_SCHEMAS to a file of its own,
//     <time>-<reason>-order-<schema>.sql.gz. An import finds the schema a statement
//     belongs to by reading the text of the dump as root, and the owner of an order
//     writes that text in a routine: beside the services it could end the filter of the
//     client and run as root. The file goes with its dump, and is_dump does not match it.
//   - A schema of ORDER_SCHEMAS that is absent or cannot be dumped is left out and named
//     in the summary. An invalid view of one order fails no dump of the services.
//   - The owner of an order can lock a table for as long as a session lasts, and
//     mariadb-dump waits for it. One order gets at most half of the time that is left until
//     databaseOrdersEndSeconds, so it stops neither the run nor the orders after it.
//   - The summary goes to the termination log, and to the scratch directory for the
//     container that uploads. It stays below the 4096 bytes the kubelet keeps: 20
//     dumps and 10 schemas are named at most.
const databaseDumpScript = databaseTargetScriptPrelude + databaseVolumeScriptPrelude + databaseLockScript + `
summary() {
  local name separator='' schema
  mapfile -t have < <(dumps)
  printf '{"file":"%s","sizeBytes":%s,"dumps":[' "$1" "$2"
  for name in "${have[@]:0:20}"; do
    printf '%s{"file":"%s","sizeBytes":%s}' "$separator" "$name" "$(stat -c %s "$dir/$name")"
    separator=,
  done
  printf '],"missing":['
  separator=''
  for schema in "${left_out[@]:0:10}"; do
    printf '%s"%s"' "$separator" "$schema"
    separator=,
  done
  printf '],"missingCount":%d}' "${#left_out[@]}"
}

finish() {
  summary "$1" "$2" >"$scratch/summary.json"
  cat "$scratch/summary.json" >"$log"
}

# mariadb-dump ARGS... runs the client of that name and stops it after DUMP_LIMIT seconds,
# when that is set. The limit is here because timeout cannot run a function like tgt_dump.
mariadb-dump() {
  local status=0
  timeout "${DUMP_LIMIT:-0}" mariadb-dump "$@" || status=$?
  if [ "$status" = 124 ]; then
    echo "mariadb-dump did not end within $DUMP_LIMIT seconds" >&2
  fi
  return "$status"
}

# dump_schemas SCHEMA... prints a dump of the schemas.
dump_schemas() {
  tgt_dump --single-transaction --skip-add-locks --skip-no-autocommit --routines --events --databases "$@"
}

# ends_complete FILE reports whether the last line of a packed dump is there.
ends_complete() {
  local last
  last=$(gzip -dc "$1" | tail -n 1) && [[ $last == '` + databaseDumpLastLine + `'* ]]
}

rm -f -- "${dir:?}"/*.sql.gz.tmp
mapfile -t have < <(dumps)
if [ -n "${RETENTION_DAYS:-}" ] && [ "${#have[@]}" -gt 0 ]; then
  newest=${have[0]%%-*}
  cutoff=$(date -u -d "${newest:0:4}-${newest:4:2}-${newest:6:2} ${newest:9:2}:${newest:11:2}:${newest:13:2} UTC $RETENTION_DAYS days ago" +%Y%m%dT%H%M%SZ)
  for name in "${have[@]:1}"; do
    if [[ ${name%%-*} < $cutoff ]]; then
      rm -f -- "${dir:?}/${name:?}" "$dir/${name%.sql.gz}"-order-*.sql.gz
      echo "deleted $name, which is more than $RETENTION_DAYS days older than the newest dump"
    fi
  done
fi

present=$(tgt_sql "$TARGET_HOST" -e 'SELECT s.SCHEMA_NAME, COUNT(t.TABLE_NAME) FROM information_schema.SCHEMATA s LEFT JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = s.SCHEMA_NAME GROUP BY s.SCHEMA_NAME')
declare -A tables=()
while IFS=$'\t' read -r schema count; do
  if [ -n "$schema" ]; then
    tables[$schema]=$count
  fi
done <<<"$present"

schemas=()
services=()
missing=()
orders=()
left_out=()
while read -r service list described; do
  if [ -z "$service" ]; then
    continue
  fi
  complete=1
  IFS=, read -r -a wanted <<<"$list"
  for schema in "${wanted[@]}"; do
    if [ "${tables[$schema]:-0}" -gt 0 ]; then
      schemas+=("$schema")
    else
      complete=0
      missing+=("$schema")
    fi
  done
  if [ "$complete" = 1 ]; then
    services+=("\"$service\":$described")
  fi
done <<<"${DUMP_SERVICES:-}"
if [ "${#missing[@]}" -gt 0 ]; then
  if [ "$DUMP_REASON" != ` + databaseDumpReasonSafety + ` ]; then
    fail "SchemaMissing: ${missing[*]}"
  fi
  left_out+=("${missing[@]}")
fi
while read -r schema; do
  if [ -z "$schema" ]; then
    continue
  fi
  if [ -n "${tables[$schema]+present}" ]; then
    orders+=("$schema")
  else
    left_out+=("$schema")
  fi
done <<<"${ORDER_SCHEMAS:-}"

if [ "${#schemas[@]}" = 0 ]; then
  echo "no schema to save"
  finish "" 0
  exit 0
fi

# Two dumps never carry the same time, so the newest one is always unambiguous.
stamp=$(date -u +%Y%m%dT%H%M%SZ)
while compgen -G "$dir/$stamp-*" >/dev/null; do
  sleep 1
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
done
name=$stamp-$DUMP_REASON.sql.gz
tmp=$dir/$name.tmp
described=$(IFS=,; printf '%s' "${services[*]}")
if ! {
  {
    printf '%s\n' "` + databaseDumpHeaderPrefix + `${DUMP_META}{$described}}" &&
      dump_schemas "${schemas[@]}"
  } | gzip >"$tmp"
} 2>"$scratch/dump.err"; then
  rm -f -- "${tmp:?}"
  fail "DumpFailed: $(tail_of "$scratch/dump.err")"
fi
if ! ends_complete "$tmp"; then
  rm -f -- "${tmp:?}"
  fail "DumpIncomplete: the last line of the dump is missing"
fi
sync "$tmp"
mv "$tmp" "$dir/$name"
sync "$dir"
size=$(stat -c %s "$dir/$name")
echo "wrote $name ($size bytes) with the schemas ${schemas[*]}"

for schema in "${orders[@]}"; do
  file=${name%.sql.gz}-order-$schema.sql.gz
  tmp=$dir/$file.tmp
  limit=$(((` + databaseOrdersEndSeconds + ` - SECONDS) / 2))
  if { DUMP_LIMIT=$((limit > 0 ? limit : 1)) dump_schemas "$schema" | gzip >"$tmp"; } 2>"$scratch/dump.err" && ends_complete "$tmp"; then
    sync "$tmp"
    mv "$tmp" "$dir/$file"
    sync "$dir"
    echo "wrote $file"
  else
    rm -f -- "${tmp:?}"
    left_out+=("$schema")
    echo "left out the schema $schema of an order: $(tail_of "$scratch/dump.err")" >&2
  fi
done
finish "$name" "$size"
`

// databaseUploadScript copies the dumps the bucket does not have yet. It runs in the
// backup-shifter image, which has no flock, so it takes no lock: a dump does not
// change once it has its name. A failed upload fails the run and leaves the dump on
// the volume, and the next run copies it. Nothing is deleted in the bucket.
//
// The slash after the remote tells rclone that it is a directory. Without it rclone asks
// the bucket first, and takes a request that fails for the answer that it is a file.
//
// It is the first container of the pod, whose message a reader of the Job gets, so it
// repeats the summary of the dump.
const databaseUploadScript = databaseVolumeScriptPrelude + `
if ! rclone copy "$dir" "$BACKUP_REMOTE/" --include '/*.sql.gz' 2>"$scratch/upload.err"; then
  fail "UploadFailed: $(tail_of "$scratch/upload.err")"
fi
echo "copied the dumps to $BACKUP_REMOTE"
cat "$scratch/summary.json" >"$log"
`

// databaseSelectScript finds the dump a restore works on, among the names on stdin.
const databaseSelectScript = `
# choose prints DUMP_FILE when it is set and among the names. Otherwise it prints the
# newest dump that started at or before TARGET_STAMP.
choose() {
  local name chosen=''
  while read -r name; do
    if ! is_dump "$name"; then
      continue
    fi
    if [ -n "${DUMP_FILE:-}" ]; then
      if [ "$name" = "$DUMP_FILE" ]; then
        chosen=$name
      fi
    elif ! [[ ${name%%-*} > $TARGET_STAMP ]] && [[ $name > $chosen ]]; then
      chosen=$name
    fi
  done
  printf '%s' "$chosen"
}
`

// databaseFetchScript downloads the dump of a restore when the bucket has a newer
// matching one than the volume. It runs in the backup-shifter image, before the
// container that reads the dump, and takes no lock: the file gets its name in one step.
// Two restores can download the same file at once, and the second one then finds the
// name taken.
//
// It downloads under the suffix .fetch, which databaseDumpScript does not delete. The
// remote has a slash as in databaseUploadScript: rclone would list nothing for a file.
const databaseFetchScript = databaseVolumeScriptPrelude + databaseSelectScript + `
if ! rclone lsf --files-only "$BACKUP_REMOTE/" >"$scratch/remote" 2>"$scratch/fetch.err"; then
  fail "DumpReadFailed: listing $BACKUP_REMOTE: $(tail_of "$scratch/fetch.err")"
fi
remote=$(choose <"$scratch/remote")
have=$(dumps | choose)
if ! [[ $remote > $have ]]; then
  echo "the bucket has no newer dump than the volume"
  exit 0
fi
tmp=$dir/$remote.fetch
if ! rclone copyto --inplace "$BACKUP_REMOTE/$remote" "$tmp" 2>"$scratch/fetch.err"; then
  rm -f -- "${tmp:?}"
  fail "DumpReadFailed: downloading $remote: $(tail_of "$scratch/fetch.err")"
fi
sync "$dir"
if ! mv "$tmp" "$dir/$remote" 2>"$scratch/fetch.err" && [ ! -e "$dir/$remote" ]; then
  fail "DumpReadFailed: storing $remote: $(tail_of "$scratch/fetch.err")"
fi
echo "downloaded $remote"
`

// databaseVerifyScript reads the dump of a restore from the first byte to the last and
// leaves its name, its size and its header as JSON. It needs no connection to the
// database. A damaged dump fails the run: an older one would restore an older state
// than the one that was asked for.
//
// It holds the lock, so no run deletes the dump while it is read, and it removes what a
// killed download left behind a day ago.
const databaseVerifyScript = databaseVolumeScriptPrelude + databaseSelectScript + databaseLockScript + `
find "$dir" -maxdepth 1 -name '*.sql.gz.fetch' -mmin +1440 -delete
name=$(dumps | choose)
if [ -z "$name" ]; then
  if [ -n "${DUMP_FILE:-}" ]; then
    fail "DumpNotFound: $DUMP_FILE is no longer there"
  fi
  fail "DumpNotFound: there is no dump at or before $TARGET_STAMP"
fi
file=$dir/$name
if ! last=$(gzip -dc "$file" 2>"$scratch/verify.err" | tail -n 1); then
  fail "DumpCorrupt: $name does not unpack: $(tail_of "$scratch/verify.err")"
fi
if [[ $last != '` + databaseDumpLastLine + `'* ]]; then
  fail "DumpCorrupt: $name ends before its last line"
fi
# head closes the pipe early, which is no failure of gzip.
header=$(set +o pipefail; gzip -dc "$file" 2>/dev/null | head -c 4096 | head -n 1)
prefix='` + databaseDumpHeaderPrefix + `'
if [[ $header != "$prefix"'{"version":` + databaseDumpHeaderVersion + `,'*'}}' ]]; then
  fail "DumpCorrupt: $name has no header of version ` + databaseDumpHeaderVersion + `"
fi
printf '{"file":"%s","sizeBytes":%s,"header":%s}' "$name" "$(stat -c %s "$file")" "${header#"$prefix"}" >"$log"
echo "$name is complete"
`

// databaseImportScript replaces the schemas IMPORT_SCHEMAS with their state in
// DUMP_FILE, as root on one node of the MariaDB.
//
//   - It fails with DumpChanged when the file is not the one that was verified, and with
//     DatabaseInUse when a node has a session on one of the schemas. Until then no
//     schema has changed.
//   - It drops each schema and creates it again with the character set and the collation
//     of the dump, so a table that is younger than the dump goes. The switch for foreign
//     keys is needed because DROP removes the tables one after the other.
//   - --one-database makes the client skip every statement of the dump that belongs to
//     another service. A schema the MariaDB lacks is created empty by the dump. The
//     client follows the text of the dump for that, so databaseDumpScript keeps the
//     schemas of orders out of it.
//
// A run that was killed halfway left a part of the data behind. The next run starts from
// the first schema again.
const databaseImportScript = databaseTargetScriptPrelude + databaseVolumeScriptPrelude + databaseLockScript + `
file=$dir/$DUMP_FILE
size=$(stat -c %s "$file" 2>/dev/null || echo 0)
if [ "$size" != "$DUMP_SIZE" ]; then
  fail "DumpChanged: $DUMP_FILE had $DUMP_SIZE bytes when it was checked and has $size now"
fi
mapfile -t schemas <<<"$IMPORT_SCHEMAS"

if ! gzip -dc "$file" 2>"$scratch/import.err" | grep -a '^CREATE DATABASE ' >"$scratch/databases"; then
  fail "DumpChanged: $DUMP_FILE names no schema: $(tail_of "$scratch/import.err")"
fi
declare -A options=()
pattern="^CREATE DATABASE /\*!32312 IF NOT EXISTS\*/ $bt([^$bt]+)$bt /\*!40100 DEFAULT (CHARACTER SET [a-z0-9_]+( COLLATE [a-z0-9_]+)?) \*/;"
while read -r line; do
  if [[ $line =~ $pattern ]]; then
    options[${BASH_REMATCH[1]}]=${BASH_REMATCH[2]}
  fi
done <"$scratch/databases"
names=()
for schema in "${schemas[@]}"; do
  if [ -z "${options[$schema]:-}" ]; then
    fail "DumpChanged: $DUMP_FILE does not create the schema $schema"
  fi
  names+=("$(sql_str "$schema")")
done
list=$(IFS=,; printf '%s' "${names[*]}")

for node in $TARGET_NODES; do
  if ! sessions=$(tgt_sql "$node" -e "SELECT DISTINCT CONCAT(USER, '@', HOST) FROM information_schema.PROCESSLIST WHERE DB IN ($list) LIMIT 5" 2>"$scratch/import.err"); then
    fail "ImportFailed: asking $node for sessions: $(tail_of "$scratch/import.err")"
  fi
  if [ -n "$sessions" ]; then
    fail "DatabaseInUse: ${sessions//$'\n'/, }"
  fi
done

for schema in "${schemas[@]}"; do
  if ! {
    tgt_sql "$TARGET_HOST" -e "SET SESSION foreign_key_checks=0; CREATE OR REPLACE DATABASE $(sql_id "$schema") ${options[$schema]}" &&
      gzip -dc "$file" | tgt_sql "$TARGET_HOST" --one-database "$schema"
  } 2>"$scratch/import.err"; then
    fail "ImportFailed: schema $schema: $(tail_of "$scratch/import.err")"
  fi
  echo "imported the schema $schema from $DUMP_FILE"
done
`
