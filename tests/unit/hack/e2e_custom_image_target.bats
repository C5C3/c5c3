#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify make e2e-custom-image, the local entry point of the custom image
# suites (docs/reference/testing/custom-image-e2e-tests.md):
#   - the Makefile declares the target and marks it phony;
#   - against stubs of kubectl and chainsaw, the target starts the suites
#     only when a cluster is reachable and holds the ControlPlane
#     controlplane in openstack, and then runs them with the configuration
#     of tests/e2e/; each refusal names its cause.
#
# Usage: bin/bats tests/unit/hack/e2e_custom_image_target.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

MAKEFILE="$PROJECT_ROOT/Makefile"

@test "the Makefile declares the phony target" {
  assert_file_matches "the Makefile declares the target" "$MAKEFILE" '^e2e-custom-image:$'
  assert_file_matches "the target is phony" "$MAKEFILE" '^\.PHONY: e2e-custom-image$'
}

@test "make e2e-custom-image starts the suites only on a cluster with the ControlPlane" {
  local tmp desc version_rc cp_rc want_rc want_msg ran
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/target.XXXXXX")"
  # The chainsaw stub records its arguments, so a run shows what it started.
  stub_script chainsaw <<'EOF'
printf '%s\n' "$*" >"$STUB_RAN"
EOF

  while IFS='|' read -r desc version_rc cp_rc want_rc want_msg; do
    rm -f "$tmp/ran"
    stub_on kubectl 'version *' --rc "$version_rc"
    stub_on kubectl 'get controlplane controlplane -n openstack' --rc "$cp_rc"
    run with_stubs env STUB_RAN="$tmp/ran" make -s -C "$PROJECT_ROOT" e2e-custom-image
    ran="$(cat "$tmp/ran" 2>/dev/null || echo 'did not run')"
    soft assert_eq "$desc: make exits $want_rc" "$want_rc" "$([ "$status" -eq 0 ] && echo 0 || echo non-zero)"
    if [ -n "$want_msg" ]; then
      soft assert_contains "$desc: the refusal names its cause" "$output" "$want_msg"
      soft assert_eq "$desc: chainsaw does not run" "did not run" "$ran"
    else
      soft assert_eq "$desc: chainsaw runs every suite with the e2e configuration" \
        "test --config tests/e2e/chainsaw-config.yaml tests/e2e-custom-image/" "$ran"
    fi
  done <<'EOF'
no reachable cluster|1|0|non-zero|kubectl is not configured or no cluster is reachable
no ControlPlane|0|1|non-zero|the custom image suites patch the ControlPlane of the Quick Start (ControlPlane); bring that devstack up first
both preflights pass|0|0|0|
EOF
}
