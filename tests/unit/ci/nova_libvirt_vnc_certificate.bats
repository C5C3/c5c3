#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-nova-libvirt/server-boot/install-vnc-certificate.sh, which
# installs the certificate of the node's VNC displays in place of
# kvm-node-agent:
#   - the three entries of the Secret become the three files QEMU reads, each
#     under its own name once it is complete, and every running domain then
#     loads them
#   - a node without a running domain gets the files all the same
#   - a Secret that is missing or incomplete is read again, and after the last
#     try the script exits 1 and has written nothing
#   - a node without a running libvirt-e2e pod, a file that cannot be written
#     and a domain that refuses the reload each fail the script
#
# kubectl is a fake that runs the writes of the script against a directory of
# the test. No libvirt is involved.
#
# Usage: bin/bats tests/unit/ci/nova_libvirt_vnc_certificate.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-nova-libvirt/server-boot/install-vnc-certificate.sh"
POD=pod/libvirt-e2e-a
GET_SECRET='get secret tls-vnc-node-1 -n nova-e2e --ignore-not-found -o *'
VIRSH="exec -n nova-e2e $POD -c libvirtd -- virsh -c qemu:///system"

# The Secret holds all three entries, one pod runs, and its libvirt runs two
# domains. virsh ends a list with a blank line.
setup() {
  ROOT="$BATS_TEST_TMPDIR/node"
  mkdir -p "$ROOT/etc/pki/libvirt-vnc"
  export ROOT
  stub_on sleep '*'
  stub_on kubectl "$GET_SECRET" --out "$(entries 'the CA' 'the certificate' 'the key')"
  stub_on kubectl 'get pod -n nova-e2e -o name *' --out "$POD"
  # exec -i -n nova-e2e <pod> -c libvirtd -- sh -c <script> sh <file>: the
  # script runs, with the file below $ROOT.
  stub_on kubectl "exec -i -n nova-e2e $POD -c libvirtd -- sh -c *" --exec '
    shift 8
    /bin/sh -c "$3" sh "$ROOT$5"'
  stub_on kubectl "$VIRSH list --name" --out $'instance-1\ninstance-2\n'
  # virsh takes a number for --type, and without it the displays of every type.
  stub_on kubectl "$VIRSH domdisplay-reload instance-1"
  stub_on kubectl "$VIRSH domdisplay-reload instance-2"
}

# entries [<text>...]: the texts as the jsonpath prints them, in base64 with a
# space between two.
entries() {
  local text out=""
  for text in "$@"; do
    out="$out $(printf '%s\n' "$text" | base64)"
  done
  printf '%s' "${out# }"
}

run_script() {
  run --separate-stderr with_stubs env NAMESPACE=nova-e2e VNC_CERTIFICATE_TRIES=3 bash "$SCRIPT" "$@"
}

# files: each file in the directory of the node with its content.
files() {
  (cd "$ROOT/etc/pki/libvirt-vnc" && for file in *; do
    [ ! -e "$file" ] || printf '%s=%s\n' "$file" "$(cat "$file")"
  done)
}

reloads() {
  stub_calls kubectl | sed -n "s|^$VIRSH domdisplay-reload ||p"
}

@test "the three entries become the files QEMU reads, and every running domain loads them" {
  run_script node-1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "each file holds its entry, and no temporary file is left" "ca-cert.pem=the CA
server-cert.pem=the certificate
server-key.pem=the key" "$(files)"
  assert_eq "nobody but the owner can read the key" "-rw-------" \
    "$(ls -l "$ROOT/etc/pki/libvirt-vnc/server-key.pem" | cut -c1-10)"
  assert_eq "both domains load the files" "instance-1
instance-2" "$(reloads)"
  assert_contains "it says where the files are" "$output" \
    "OK: the certificate of tls-vnc-node-1 is in /etc/pki/libvirt-vnc of node-1"
  assert_contains "it asks for the pod that runs on the node" "$(stub_calls kubectl)" \
    "--field-selector spec.nodeName=node-1,status.phase=Running"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
}

@test "a node without a running domain gets the files" {
  stub_on kubectl "$VIRSH list --name" --out-raw $'\n'
  run_script node-1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the files are there" 3 "$(files | grep -c .)"
  assert_eq "nothing is reloaded" "" "$(reloads)"
}

@test "a Secret that comes late is waited for" {
  stub_on kubectl "$GET_SECRET" --out "$(entries 'the CA' 'the certificate')" --times 1
  stub_on kubectl "$GET_SECRET" --out '' --times 1
  run_script node-1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it waits twice" 2 "$(stub_calls sleep | grep -c .)"
  assert_contains "the files hold the complete Secret" "$(files)" "server-key.pem=the key"
}

# check_no_certificate <option>...: the script ends without a file when the
# Secret answers this to every read.
check_no_certificate() {
  stub_on kubectl "$GET_SECRET" "$@"
  run_script node-1
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the Secret" \
    "ERROR: the Secret tls-vnc-node-1 holds no complete certificate" "$output"
  assert_eq "it reads the Secret three times" 3 "$(stub_calls kubectl | grep -c '^get secret ')"
  assert_eq "it writes no file" "" "$(files)"
}
bats_test_function --description "a missing Secret exits 1" -- check_no_certificate --out ''
bats_test_function --description "a Secret without a key exits 1" -- \
  check_no_certificate --out 'Y2E= Y2VydA=='

@test "a node without a libvirt-e2e pod exits 1" {
  stub_on kubectl 'get pod -n nova-e2e -o name *' --out ''
  run_script node-1
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the node" "ERROR: no libvirt-e2e pod runs on node-1" "$output"
  assert_eq "it writes no file" "" "$(files)"
}

@test "a file that cannot be written fails the script before any reload" {
  rmdir "$ROOT/etc/pki/libvirt-vnc"
  run_script node-1
  assert_nonzero_exit "the script fails" "$status"
  assert_contains "the message of the shell reaches stderr" "$stderr" "ca-cert.pem.tmp"
  assert_eq "it does not say that the files are there" "" "$output"
  assert_eq "nothing is reloaded" "" "$(reloads)"
  mkdir -p "$ROOT/etc/pki/libvirt-vnc"
}

@test "a domain that refuses the reload fails the script" {
  stub_on kubectl "$VIRSH domdisplay-reload instance-1" --rc 1 --err 'error: no VNC display'
  run_script node-1
  assert_eq "the script exits 1" 1 "$status"
  assert_contains "virsh's message reaches stderr" "$stderr" 'error: no VNC display'
  assert_not_contains "it does not call the domain loaded" "$output" "OK: instance-1"
}

@test "a call without a node prints the usage" {
  run_script
  assert_nonzero_exit "the script fails" "$status"
  assert_contains "the usage names the argument" "$stderr" "usage: install-vnc-certificate.sh <node>"
  assert_eq "it calls no kubectl" "" "$(stub_calls kubectl)"
}
