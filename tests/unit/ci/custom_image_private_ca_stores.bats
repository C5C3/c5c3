#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-custom-image/private-ca/stores.py, which step 4 of
# docs/guides/add-a-private-ca-to-a-service-image.md and the step
# "Prove the CA in the image" of .github/workflows/custom-image.yaml run in
# the image. Here it runs with the python3 of the host: SSL_CERT_FILE stands
# in for the system bundle, and a fake certifi module returns the file that
# stands in for its cacert.pem.
#   - a CA in both stores prints "system 1 of 1" and "certifi 1 of 1" and
#     exits 0, and two CAs in both print "2 of 2" for each store;
#   - a CA that certifi lacks, or that both stores lack, prints "0 of 1" for
#     each store that lacks it and exits 1;
#   - a certificate that is no CA counts as missing from both stores;
#   - stdin without a certificate exits 1 with "no certificate on stdin".
# The tests skip without python3 or openssl.
#
# Usage: bin/bats tests/unit/ci/custom_image_private_ca_stores.bats

load '../../lib/bats/common'

STORES="$PROJECT_ROOT/tests/e2e-custom-image/private-ca/stores.py"

setup() {
  require_tool python3 openssl
  CERTS="$BATS_TEST_TMPDIR/certs"
  mkdir -p "$CERTS" "$BATS_TEST_TMPDIR/py" "$BATS_TEST_TMPDIR/empty"
  write_cert "$CERTS/a.crt" "bats CA a" CA:TRUE
  write_cert "$CERTS/b.crt" "bats CA b" CA:TRUE
  write_cert "$CERTS/leaf.crt" "bats leaf" CA:FALSE
  cat "$CERTS/a.crt" "$CERTS/b.crt" >"$CERTS/ab.crt"
  printf '%s\n' 'import os' '' '' 'def where():' '    return os.environ["FAKE_CERTIFI"]' \
    >"$BATS_TEST_TMPDIR/py/certifi.py"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_cert <file> <common name> <CA:TRUE|CA:FALSE> — write a self-signed
# certificate with the basic constraint.
write_cert() {
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=$2" \
    -addext "basicConstraints=critical,$3" \
    -keyout "$BATS_TEST_TMPDIR/key.pem" -out "$1" 2>/dev/null
}

# run_stores <system bundle> <certifi bundle> <stdin> — run stores.py as the
# image runs it, with python -c, and the file <stdin> on its stdin. The
# system bundle is SSL_CERT_FILE beside an empty SSL_CERT_DIR.
run_stores() {
  cd "$BATS_TEST_TMPDIR"
  run env PYTHONPATH="$BATS_TEST_TMPDIR/py" SSL_CERT_FILE="$1" SSL_CERT_DIR="$BATS_TEST_TMPDIR/empty" \
    FAKE_CERTIFI="$2" python3 -c "$(cat "$STORES")" <"$3"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a CA in both stores passes with 1 of 1 for each store" {
  run_stores "$CERTS/a.crt" "$CERTS/a.crt" "$CERTS/a.crt"
  assert_eq "stores.py exits 0" 0 "$status"
  assert_eq "it counts the CA in both stores" "system 1 of 1
certifi 1 of 1" "$output"
}

@test "two CAs in both stores pass with 2 of 2 for each store" {
  run_stores "$CERTS/ab.crt" "$CERTS/ab.crt" "$CERTS/ab.crt"
  assert_eq "stores.py exits 0" 0 "$status"
  assert_eq "it counts both CAs in both stores" "system 2 of 2
certifi 2 of 2" "$output"
}

@test "a CA that certifi lacks fails with 0 of 1 for certifi" {
  run_stores "$CERTS/a.crt" "$CERTS/b.crt" "$CERTS/a.crt"
  assert_eq "stores.py exits 1" 1 "$status"
  assert_eq "it counts the CA in the system bundle alone" "system 1 of 1
certifi 0 of 1" "$output"
}

@test "a CA that both stores lack fails with 0 of 1 for each store, as on the published image" {
  run_stores "$CERTS/b.crt" "$CERTS/b.crt" "$CERTS/a.crt"
  assert_eq "stores.py exits 1" 1 "$status"
  assert_eq "it counts the CA in neither store" "system 0 of 1
certifi 0 of 1" "$output"
}

@test "a certificate that is no CA counts as missing from both stores" {
  run_stores "$CERTS/leaf.crt" "$CERTS/leaf.crt" "$CERTS/leaf.crt"
  assert_eq "stores.py exits 1" 1 "$status"
  assert_eq "neither store lists it" "system 0 of 1
certifi 0 of 1" "$output"
}

@test "stdin without a certificate fails with no certificate on stdin" {
  : >"$BATS_TEST_TMPDIR/empty.crt"
  run_stores "$CERTS/a.crt" "$CERTS/a.crt" "$BATS_TEST_TMPDIR/empty.crt"
  assert_eq "stores.py exits 1" 1 "$status"
  assert_eq "it names the empty input" "no certificate on stdin" "$output"
}
