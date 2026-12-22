#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/lib/bats/stubs.bash, the rule-driven command fakes: a rule
# answers with stdout, stderr and a status, the newest matching rule wins, a
# --times rule falls back to the older one once used up, --out '' prints
# nothing and --out-raw no newline, --out-file prints the file as it was at
# declaration, --exec sees the arguments and $STUB_DIR/state, an unmatched
# call exits 99 with its message, stub_calls lists every call and nothing
# for an unknown command, stub_script runs its body and logs the call,
# calls.log holds the calls to every fake in their order but those a
# --no-log rule or fake answered, stub_calls_matching prints its matching
# lines, stub_calls_clear empties the logs and keeps the rules,
# stub_unmatched prints the calls no rule matched, also when the caller hid
# them, a fake answers with the environment cleared, with_stubs leaves the
# PATH of the test alone, stub_clock moves the clock of date on with each
# +%s call and passes every other call on, stub_http answers curl with the
# code, the exit status and the -o file of each kind of answer, by a pattern
# over the method and the URL, and refuses a call of curl it does not know,
# and every usage error has its message.
#
# Usage: bin/bats tests/unit/lib/bats_stubs.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

@test "a rule answers with stdout, stderr and its status" {
  stub_on kubectl 'get pods *' --out 'pod-a' --err 'warning: old' --rc 3

  run --separate-stderr with_stubs kubectl get pods -n chaos
  assert_failure 3
  assert_output 'pod-a'
  assert_equal "$stderr" 'warning: old'
}

@test "the newest matching rule wins and an older one answers what it does not match" {
  stub_on kubectl '*' --out 'default'
  stub_on kubectl 'get pods *' --out 'pods'

  run with_stubs kubectl get pods -n x
  assert_output 'pods'
  run with_stubs kubectl get nodes
  assert_output 'default'
}

@test "a --times rule answers its calls, then the older rule answers" {
  stub_on kubectl 'get events *' --out 'later'
  stub_on kubectl 'get events *' --out 'first' --times 2

  run with_stubs kubectl get events -A
  assert_output 'first'
  run with_stubs kubectl get events -A
  assert_output 'first'
  run with_stubs kubectl get events -A
  assert_output 'later'
}

@test "--out '' prints nothing and --out-raw prints no newline" {
  stub_on kubectl 'empty' --out ''
  stub_on kubectl 'raw' --out-raw 'no newline'
  stub_on kubectl 'lines' --out "$(printf 'one\ntwo')"

  with_stubs kubectl empty >"$BATS_TEST_TMPDIR/empty"
  assert_size_zero "$BATS_TEST_TMPDIR/empty"
  with_stubs kubectl raw >"$BATS_TEST_TMPDIR/raw"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/raw" | tr -s ' ')" ' n o n e w l i n e'
  run with_stubs kubectl lines
  assert_output "$(printf 'one\ntwo')"
}

@test "--out-file prints the file as it was at declaration" {
  printf 'first\n\n' >"$BATS_TEST_TMPDIR/answer"
  stub_on kubectl '*' --out-file "$BATS_TEST_TMPDIR/answer"
  echo changed >"$BATS_TEST_TMPDIR/answer"

  with_stubs kubectl get >"$BATS_TEST_TMPDIR/out"
  assert_equal "$(od -An -c "$BATS_TEST_TMPDIR/out" | tr -s ' ')" ' f i r s t \n \n'
}

@test "--exec sees the arguments and keeps state under STUB_DIR/state" {
  # shellcheck disable=SC2016
  stub_on kubectl 'get *' --exec '
    n=0
    [ ! -f "$STUB_DIR/state/n" ] || read -r n <"$STUB_DIR/state/n"
    n=$((n + 1))
    echo "$n" >"$STUB_DIR/state/n"
    echo "call $n: $2"
    [ "$n" -lt 2 ] || exit 7'

  run with_stubs kubectl get pods
  assert_success
  assert_output 'call 1: pods'
  run with_stubs kubectl get nodes
  assert_failure 7
  assert_output 'call 2: nodes'
}

@test "an unmatched call exits 99 with its message" {
  stub_on kubectl 'get pods'

  run --separate-stderr with_stubs kubectl delete pod x
  assert_failure 99
  assert_output ''
  assert_equal "$stderr" 'stub kubectl: no rule matches: delete pod x'
}

@test "stub_calls lists every call and nothing for an unknown command" {
  stub_on kubectl '*'
  with_stubs kubectl get pods -n "a b"
  with_stubs kubectl delete pod x

  run stub_calls kubectl
  assert_success
  assert_output "$(printf 'get pods -n a b\ndelete pod x')"
  run stub_calls helm
  assert_success
  assert_output ''
}

@test "stub_script runs its body with the arguments and logs the call" {
  stub_script docker <<'BODY'
echo "docker saw $# arguments: $*"
exit 4
BODY

  run with_stubs docker build -t x .
  assert_failure 4
  assert_output 'docker saw 4 arguments: build -t x .'
  run stub_calls docker
  assert_output 'build -t x .'
}

@test "stub_calls without an argument prints the calls to every fake in call order" {
  stub_on kubectl '*'
  stub_script docker <<'BODY'
exit 0
BODY
  with_stubs kubectl get pods
  with_stubs docker build -t "a b" .
  with_stubs kubectl
  run with_stubs kubectl get nodes

  run stub_calls
  assert_success
  # A call without arguments keeps the blank after its command, as the line
  # of echo "kubectl $*" does.
  assert_output "$(printf 'kubectl get pods\ndocker build -t a b .\nkubectl \nkubectl get nodes')"
  # The log of a command holds its arguments alone.
  assert_equal "$(stub_calls docker)" 'build -t a b .'
}

@test "stub_calls without an argument prints nothing before the first call" {
  run stub_calls
  assert_success
  assert_output ''

  stub_on kubectl '*'
  assert_file_exists "$STUB_DIR/calls.log"
  assert_size_zero "$STUB_DIR/calls.log"
  run stub_calls
  assert_success
  assert_output ''
}

@test "an unmatched call shows in calls.log, and a call is logged before its answer" {
  # shellcheck disable=SC2016
  stub_on kubectl 'get *' --exec 'cat "$STUB_DIR/calls.log"'

  run with_stubs kubectl delete pod x
  assert_failure 99
  run with_stubs kubectl get pods
  assert_output "$(printf 'kubectl delete pod x\nkubectl get pods')"
}

@test "a --no-log rule and a --no-log fake leave calls.log to their body" {
  # shellcheck disable=SC2016
  stub_on kubectl 'apply *' --no-log --exec 'echo "kubectl $* [kinds: $(cat)]" >>"$STUB_DIR/calls.log"'
  stub_on kubectl 'get *' --out pod-a --no-log
  stub_on kubectl 'delete *'
  # shellcheck disable=SC2016
  stub_script --no-log docker <<'BODY'
[ "$1" != load ] || echo "docker load <<< $(cat)" >>"$STUB_DIR/calls.log"
BODY

  with_stubs kubectl apply -f - <<<Pod
  run with_stubs kubectl get pods
  assert_output pod-a
  with_stubs docker load <<<image
  with_stubs docker tag a b
  with_stubs kubectl delete pod x

  run stub_calls
  assert_output "$(printf 'kubectl apply -f - [kinds: Pod]\ndocker load <<< image\nkubectl delete pod x')"
  # The log of the command itself holds every call.
  assert_equal "$(stub_calls kubectl)" "$(printf 'apply -f -\nget pods\ndelete pod x')"
  assert_equal "$(stub_calls docker)" "$(printf 'load\ntag a b')"
}

@test "--no-log takes no value and goes with every other option" {
  stub_on kubectl '*' --no-log --out first --times 1
  stub_on kubectl 'fail' --err 'went wrong' --rc 4 --no-log

  run with_stubs kubectl get
  assert_output first
  run with_stubs kubectl fail
  assert_failure 4
  assert_output 'went wrong'
  # The rule is used up, so the call goes unmatched and is logged.
  run with_stubs kubectl get
  assert_failure 99
  assert_equal "$(stub_calls)" 'kubectl get'
}

@test "stub_calls_matching prints the matching lines of calls.log" {
  stub_on kubectl '*'
  stub_on helm '*'
  with_stubs kubectl get pods
  with_stubs helm upgrade x
  with_stubs kubectl delete pod x

  run stub_calls_matching '^kubectl (delete|patch) '
  assert_success
  assert_output 'kubectl delete pod x'
  run stub_calls_matching '^kubectl '
  assert_output "$(printf 'kubectl get pods\nkubectl delete pod x')"
  # An expression that starts with a dash is no option of grep.
  with_stubs kubectl -n demo
  run stub_calls_matching '-n demo$'
  assert_output 'kubectl -n demo'

  run stub_calls_matching '^docker '
  assert_success
  assert_output ''
}

@test "stub_calls_matching prints nothing without a call and refuses a bad expression" {
  run stub_calls_matching '^kubectl '
  assert_success
  assert_output ''

  run stub_calls_matching
  assert_failure 1
  assert_output 'stub_calls_matching: usage: stub_calls_matching <extended regular expression>'

  run stub_calls_matching '('
  assert_failure 1
  assert_output "stub_calls_matching: '(' is not a valid extended regular expression"
}

@test "stub_calls_clear empties every log and keeps the rules" {
  stub_on kubectl '*' --out later
  stub_on kubectl '*' --out first --times 1
  stub_on helm '*'
  run with_stubs kubectl get
  assert_output first
  with_stubs helm list

  stub_calls_clear
  assert_equal "$(stub_calls)" ''
  assert_equal "$(stub_calls kubectl)" ''
  assert_equal "$(stub_calls helm)" ''
  assert_file_exists "$STUB_DIR/calls.log"

  # The --times rule stays used up, and the next call is logged again.
  run with_stubs kubectl get
  assert_output later
  assert_equal "$(stub_calls)" 'kubectl get'
}

@test "stub_calls_clear returns 0 before any fake" {
  run stub_calls_clear
  assert_success
  assert_output ''
}

@test "stub_unmatched prints a call no rule matched, also when the caller hides it" {
  stub_on kubectl 'get pods'

  run with_stubs bash -c 'kubectl get nodes 2>/dev/null || true; kubectl get pods'
  assert_success
  assert_output ''
  run stub_unmatched
  assert_success
  assert_output 'kubectl get nodes'
}

@test "stub_unmatched prints nothing before the first fake and after answered calls" {
  run stub_unmatched
  assert_success
  assert_output ''

  stub_on kubectl '*' --rc 1
  run with_stubs kubectl get nodes
  assert_failure 1
  run stub_unmatched
  assert_success
  assert_output ''
}

@test "stub_unmatched still prints its lines after stub_calls_clear" {
  stub_on kubectl 'get pods'
  stub_on helm 'list'
  run with_stubs kubectl get nodes
  assert_failure 99
  stub_calls_clear
  run with_stubs helm upgrade x
  assert_failure 99

  assert_equal "$(stub_calls)" 'helm upgrade x'
  assert_equal "$(stub_unmatched)" "$(printf 'kubectl get nodes\nhelm upgrade x')"
}

@test "a fake answers when the script under test clears the environment" {
  stub_on kubectl '*' --out 'answered'
  # shellcheck disable=SC2016
  stub_on kubectl 'state' --exec 'echo "$STUB_DIR"'

  run env -i "$STUB_DIR/bin/kubectl" version
  assert_success
  assert_output 'answered'
  run env -i "$STUB_DIR/bin/kubectl" state
  assert_output "$STUB_DIR"
  assert_equal "$(stub_calls kubectl)" "$(printf 'version\nstate')"
}

@test "with_stubs puts the fakes first and leaves the PATH of the test alone" {
  local before="$PATH"
  stub_on git '*' --out 'fake git'

  # Outside run, so a with_stubs that changed PATH for good would show.
  assert_equal "$(with_stubs git status)" 'fake git'
  with_stubs git status >/dev/null
  assert_equal "$PATH" "$before"
  run git --version
  assert_output --partial 'git version'
}

@test "stub_on reports each usage error with its message and status 1" {
  run stub_on kubectl
  assert_failure 1
  assert_output 'stub_on: usage: stub_on <command> <pattern> [options]'

  run stub_on kubectl '*' --out
  assert_failure 1
  assert_output 'stub_on: usage: stub_on <command> <pattern> [options]'

  run stub_on kubectl '*' --verbose yes
  assert_failure 1
  assert_output 'stub_on: unknown option --verbose'

  run stub_on '' '*'
  assert_failure 1
  assert_output 'stub_on:  is not a command name'

  run stub_on bin/kubectl '*'
  assert_failure 1
  assert_output 'stub_on: bin/kubectl is not a command name'

  local rc
  for rc in 256 -1 x ''; do
    run stub_on kubectl '*' --rc "$rc"
    assert_failure 1
    assert_output 'stub_on: --rc needs an integer from 0 to 255'
  done

  local times
  for times in 0 -2 x ''; do
    run stub_on kubectl '*' --times "$times"
    assert_failure 1
    assert_output 'stub_on: --times needs a positive integer'
  done

  run stub_on kubectl '*' --exec 'true' --out x
  assert_failure 1
  assert_output 'stub_on: --exec takes no other answer option'

  local option
  for option in --out-raw --err --rc; do
    run stub_on kubectl '*' "$option" 1 --exec 'true'
    assert_failure 1
    assert_output 'stub_on: --exec takes no other answer option'
  done
  : >"$BATS_TEST_TMPDIR/answer"
  run stub_on kubectl '*' --exec 'true' --out-file "$BATS_TEST_TMPDIR/answer"
  assert_failure 1
  assert_output 'stub_on: --exec takes no other answer option'

  run stub_on kubectl '*' --out-file "$BATS_TEST_TMPDIR/missing"
  assert_failure 1
  assert_output "stub_on: $BATS_TEST_TMPDIR/missing does not exist"

  # None of the refused rules left a fake behind.
  assert_file_not_exists "$BATS_TEST_TMPDIR/stubs/bin/kubectl"
}

@test "--rc takes the whole range from 0 to 255" {
  stub_on kubectl 'zero' --rc 0
  stub_on kubectl 'top' --rc 255

  run with_stubs kubectl zero
  assert_success
  run with_stubs kubectl top
  assert_failure 255
}

@test "stub_script reports a missing name and an empty body" {
  run stub_script </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script docker </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script a/b <<<'true'
  assert_failure 1
  assert_output 'stub_script: a/b is not a command name'

  run stub_script --no-log <<<'true'
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'

  run stub_script --no-log docker </dev/null
  assert_failure 1
  assert_output 'stub_script: usage: stub_script <command>, body on stdin'
}

@test "stub_clock moves the clock on by its step with each +%s call" {
  stub_clock 25

  run with_stubs bash -c 'date +%s; date +%s; date +%s'
  assert_success
  assert_output "$(printf '1000000000\n1000000025\n1000000050')"
  run stub_calls date
  assert_output "$(printf '+%%s\n+%%s\n+%%s')"
}

@test "stub_clock starts at its second argument" {
  stub_clock 25 7

  run with_stubs bash -c 'date +%s; date +%s'
  assert_success
  assert_output "$(printf '7\n32')"
}

@test "stub_clock passes every other call to the real date and does not count it" {
  stub_clock 25

  run with_stubs date -u +%Y
  assert_success
  assert_output "$(date -u +%Y)"
  run with_stubs date -u +%s
  assert_success
  refute_output 1000000000
  run with_stubs date +%s
  assert_output 1000000000
  run stub_calls date
  assert_output "$(printf -- '-u +%%Y\n-u +%%s\n+%%s')"
}

@test "stub_clock without a step or with a value that is no number fails with its usage" {
  run stub_clock
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
  run stub_clock 5s
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
  run stub_clock 5 now
  assert_failure 1
  assert_output 'stub_clock: usage: stub_clock <step> [<start>]'
}

# ---------------------------------------------------------------------------
# stub_http
# ---------------------------------------------------------------------------

URL=https://api.example/v2/images/img-1

# request [<curl option>...]
# Requests $URL through the fake with OLD in the -o file $OUT, through run,
# so $output is the text of -w.
request() {
  OUT="$BATS_TEST_TMPDIR/out"
  printf OLD >"$OUT"
  run with_stubs curl -sk "$@" -o "$OUT" -w '%{http_code}' "$URL"
}

@test "stub_http --status 200 with a body answers 200 and writes the body" {
  stub_http 'GET */v2/images/img-1' --status 200 --body x
  request
  assert_success
  assert_output 200
  assert_equal "$(cat "$OUT")" x
}

@test "stub_http --status 204 without a body empties the -o file" {
  stub_http 'GET */v2/images/img-1' --status 204
  request
  assert_success
  assert_output 204
  assert_size_zero "$OUT"
}

@test "stub_http --status 503 without -f exits 0 and writes the body" {
  stub_http 'GET */v2/images/img-1' --status 503 --body x
  request
  assert_success
  assert_output 503
  assert_equal "$(cat "$OUT")" x
}

@test "stub_http --status 503 with -f exits 22 and keeps the -o file" {
  local option
  stub_http 'GET */v2/images/img-1' --status 503 --body x
  for option in -f -fsS --fail; do
    request "$option"
    assert_failure 22
    assert_output 503
    assert_equal "$(cat "$OUT")" OLD
  done
  # An error answer without -o prints no body either.
  run with_stubs curl -sf "$URL"
  assert_failure 22
  assert_output ''
}

@test "with -f, a status below 400 and no response answer as without it, and 400 exits 22" {
  stub_http 'GET */v2/images/img-1' --status 399 --body x
  request -f
  assert_success
  assert_output 399
  assert_equal "$(cat "$OUT")" x

  stub_http 'GET */v2/images/img-1' --rc 52
  request -f
  assert_failure 52
  assert_output 000

  stub_http 'GET */v2/images/img-1' --status 400 --body x
  request -f
  assert_failure 22
  assert_output 400
  assert_equal "$(cat "$OUT")" OLD
}

@test "stub_http --rc 52 answers code 000 and keeps the -o file" {
  stub_http 'GET */v2/images/img-1' --rc 52
  request
  assert_failure 52
  assert_output 000
  assert_equal "$(cat "$OUT")" OLD
}

@test "stub_http --status 200 with --rc 18 writes the part of the body that arrived" {
  stub_http 'GET */v2/images/img-1' --status 200 --body part --rc 18
  request
  assert_failure 18
  assert_output 200
  assert_equal "$(cat "$OUT")" part
}

@test "stub_http --status 200 with --rc 28 and no body keeps the -o file" {
  stub_http 'GET */v2/images/img-1' --status 200 --rc 28
  request
  assert_failure 28
  assert_output 200
  assert_equal "$(cat "$OUT")" OLD
}

@test "a -o file that cannot be written makes curl exit 23" {
  local body
  for body in x ''; do
    stub_http 'GET */v2/images/img-1' --status 200 --body "$body"
    run --separate-stderr with_stubs curl -sk -o "$BATS_TEST_TMPDIR/absent/out" -w '%{http_code}' "$URL"
    assert_failure 23
    assert_output 200
  done
}

@test "a body without -o goes to stdout in front of the -w text" {
  stub_http 'GET *' --status 200 --body '{"status":"active"}'
  run with_stubs curl -sk -w ' <%{http_code}|%{http_code}>' "$URL"
  assert_success
  assert_output '{"status":"active"} <200|200>'
}

@test "a body keeps its trailing newlines" {
  stub_http 'GET *' --status 200 --body $'x\n\n'
  request
  assert_equal "$(od -An -c "$OUT" | tr -s ' ')" ' x \n \n'
}

@test "stub_calls http lists the method and the URL of each request" {
  stub_http '*' --status 200
  with_stubs curl -sk -T "$BATS_TEST_TMPDIR/absent.img" --limit-rate 8M "$URL/file"
  with_stubs curl --silent -d '{"name":"x"}' -H 'Content-Type: application/json' "$URL"
  with_stubs curl -G --data-urlencode 'query=up == 1' --max-time 5 "$URL"
  with_stubs curl -s --noproxy '*' -u user:secret "$URL"
  with_stubs curl -s -X PATCH -d x --connect-timeout 5 "$URL"

  run stub_calls http
  assert_output "PUT $URL/file
POST $URL
GET $URL
GET $URL
PATCH $URL"
  assert_equal "$(stub_unmatched)" ''
}

@test "a GET rule does not answer a DELETE to the same URL" {
  stub_http "GET $URL" --status 200 --body x
  printf OLD >"$BATS_TEST_TMPDIR/out"

  run --separate-stderr with_stubs curl -sk -o "$BATS_TEST_TMPDIR/out" -w '%{http_code}' -X DELETE "$URL"
  assert_failure 99
  assert_output ''
  assert_equal "$stderr" "stub http: no rule matches: DELETE $URL"
  assert_equal "$(cat "$BATS_TEST_TMPDIR/out")" OLD
  assert_equal "$(stub_unmatched)" "http DELETE $URL"
}

@test "a --times rule of stub_http answers its requests, then the older rule" {
  stub_http 'GET *' --status 200
  stub_http 'GET *' --rc 52 --times 1

  request
  assert_failure 52
  assert_output 000
  request
  assert_success
  assert_output 200
}

@test "a stub_on curl rule wins only when it is declared after the first stub_http" {
  stub_on curl '*' --out before
  stub_http 'GET *' --status 200 --body http
  run with_stubs curl -s "$URL"
  assert_output http

  stub_on curl '* https://other.example/*' --out after
  stub_http 'POST *' --status 201 --body created
  run with_stubs curl -s https://other.example/x
  assert_output after
  run with_stubs curl -s "$URL"
  assert_output http
}

# assert_refused <message> <curl argument>...
# The fake refuses the call: exit 99, the message on stderr, and a line in
# the log of stub_unmatched, although a rule answers every request.
assert_refused() {
  local message="$1"
  shift
  run --separate-stderr with_stubs curl "$@"
  assert_failure 99
  assert_output ''
  assert_equal "$stderr" "stub curl: $message"
  assert_equal "$(stub_unmatched | sed -n '$p')" "curl $*"
}

@test "the curl of stub_http refuses a call it cannot answer as curl does" {
  stub_http '*' --status 200
  local option
  for option in -XPUT -i -fL -N --http1.1 --json -; do
    assert_refused "option $option is not supported" "$option" "$URL"
  done
  for option in -o -w -X -d -H --max-time; do
    assert_refused "option $option needs a value" -s "$URL" "$option"
  done
  assert_refused 'a body from stdin is not supported' -d @- "$URL"
  assert_refused 'a body from stdin is not supported' --data-urlencode @- "$URL"
  assert_refused 'a body from stdin is not supported' -T - "$URL"
  assert_refused '--write-out knows %{http_code} only' -w '%{http_code}\n' "$URL"
  assert_refused '--write-out knows %{http_code} only' -w '%{http_code} %{time_total}' "$URL"
  assert_refused 'the call names no URL' -sk
  assert_refused 'a second URL is not supported' "$URL" "$URL"
  # None of them reached a rule.
  assert_equal "$(stub_calls http)" ''
}

@test "stub_http reports each usage error with its message and leaves no curl behind" {
  local option code
  for option in '' --status; do
    run stub_http "$option" 200
    assert_failure 1
    assert_output 'stub_http: usage: stub_http <pattern> [options]'
  done
  run stub_http
  assert_failure 1
  assert_output 'stub_http: usage: stub_http <pattern> [options]'
  for option in --status --body --rc --times; do
    run stub_http 'GET *' "$option"
    assert_failure 1
    assert_output 'stub_http: usage: stub_http <pattern> [options]'
  done

  run stub_http 'GET *' --status 200 --out x
  assert_failure 1
  assert_output 'stub_http: unknown option --out'

  for code in 99 600 0200 2xx -1 ''; do
    run stub_http 'GET *' --status "$code"
    assert_failure 1
    assert_output 'stub_http: --status needs an integer from 100 to 599'
  done

  run stub_http 'GET *' --body x --rc 52
  assert_failure 1
  assert_output 'stub_http: --body needs --status'

  run stub_http 'GET *'
  assert_failure 1
  assert_output 'stub_http: an answer needs --status or a --rc other than 0'
  run stub_http 'GET *' --rc 0
  assert_failure 1
  assert_output 'stub_http: an answer needs --status or a --rc other than 0'

  # stub_on checks the values it takes over.
  for option in 256 x ''; do
    run stub_http 'GET *' --rc "$option"
    assert_failure 1
    assert_output 'stub_on: --rc needs an integer from 0 to 255'
  done
  for option in 0 x ''; do
    run stub_http 'GET *' --status 200 --times "$option"
    assert_failure 1
    assert_output 'stub_on: --times needs a positive integer'
  done

  assert_file_not_exists "$BATS_TEST_TMPDIR/stubs/bin/curl"
}
