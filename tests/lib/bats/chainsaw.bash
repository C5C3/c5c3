# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helpers of the native bats files that check or replay the shell of an
# end-to-end suite without a cluster, loaded after common.bash and
# stubs.bash:
#
#   load '../../lib/bats/chainsaw'
#
# Loaded by glance_gateway_large_upload_suite, the five custom_image_*suite
# files, operator_networkpolicy_paths, c5c3_keystone_user_probe,
# external_keystone_fixture and chaos_priority_preemption under
# tests/unit/ci/.
#
# Each takes the path of a chainsaw-test.yaml and reads its documents of kind
# Test with mikefarah yq, so a caller runs require_mikefarah_yq first. Their
# steps count as one list in document order. A YAML alias reads as the
# script it names.
#
# Runs under Bash 3.2, like every native test file.

# _suite_script_read <file> <step> <kind> <n> <expression>
# Prints what the yq expression gives for one script of the suite; the
# arguments before it are those of suite_script.
_suite_script_read() {
  local pick='.[] | select(.name == strenv(STEP))' scripts count
  if [[ "$2" =~ ^[1-9][0-9]*$ ]]; then
    pick=".[$(($2 - 1))]"
  fi
  scripts="[select(.kind == \"Test\") | explode(.) | .spec.steps[]] |
    [$pick | (.[strenv(KIND)] // [])[] | select(has(\"script\")) | .script]"
  count="$(STEP="$2" KIND="$3" yq ea "$scripts | length" "$1")" || return
  if ! [[ "$4" =~ ^[1-9][0-9]*$ ]] || [ "$4" -gt "$count" ]; then
    echo "suite_script: $1 has no script $4 under $3 of step $2" >&2
    return 1
  fi
  STEP="$2" KIND="$3" yq ea "$scripts | .[$(($4 - 1))] | $5" "$1"
}

# suite_script <file> <step> <try|catch|finally|cleanup> [<n>]
# Prints the content of the n-th script of that kind, 1 by default. <step> is
# the name of the step or its number counted from 1. Other operations, such
# as apply, are not counted. Returns 1 with a message when the suite has no
# such script, and the status of yq when it cannot read the file.
suite_script() {
  _suite_script_read "$1" "$2" "$3" "${4:-1}" .content
}

# run_suite_script <file> <step> <kind> [<n>] [<env argument>...]
# Runs that script as Chainsaw does: with <shell> -c, sh unless the script
# names another one, in the directory of the suite. The fakes come first on
# PATH. A fourth argument of digits only is <n>. The rest goes to env, its
# options first: -u DOCKER_HOST NAMESPACE=x. Prints stdout and stderr as they
# come and returns the status of the script. Without a fake kubectl it fails,
# also when another command has one, because the script would call the real
# kubectl.
run_suite_script() {
  local file="$1" step="$2" kind="$3" n=1 shell content
  shift 3
  if [[ "${1:-}" =~ ^[0-9]+$ ]]; then
    n="$1"
    shift
  fi
  # The STUB_DIR of this test, not one that an outer bats process exported.
  _stubs_init
  if [ ! -x "$STUB_DIR/bin/kubectl" ]; then
    echo 'run_suite_script: declare a fake kubectl first' >&2
    return 1
  fi
  shell="$(_suite_script_read "$file" "$step" "$kind" "$n" '.shell // "sh"')" || return
  content="$(suite_script "$file" "$step" "$kind" "$n")" || return
  (cd "$(dirname "$file")" && with_stubs env "$@" "$shell" -c "$content")
}

# suite_scripts <file> <dir>
# Writes every script of the suite to <dir>/<i>.sh, counted from 0 in
# document order, behind a #!/bin/<shell> line, and prints how many. The
# catch of the Test itself counts too. When it cannot write a script, it
# prints no count and returns the status of the command that failed.
suite_scripts() {
  local scripts count i
  scripts='[select(.kind == "Test") | explode(.) | .spec | .. |
    select(tag == "!!map" and has("script")) | .script | select(tag == "!!map")]'
  count="$(yq ea "$scripts | length" "$1")" || return
  mkdir -p "$2" || return
  for ((i = 0; i < count; i++)); do
    yq ea "$scripts | .[$i] | (\"#!/bin/\" + (.shell // \"sh\"), .content)" "$1" >"$2/$i.sh" || return
  done
  echo "$count"
}
