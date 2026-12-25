#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify stable promotion renders digest-pinned charts and uses the candidate artifacts.
# Usage: bin/bats tests/unit/ci/stable_chart_promotion.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

@test "the distribution renderer accepts pinned charts and rejects corrupted chart bytes" {
  local tmp="$BATS_TEST_TMPDIR" operator_names name op blob
  cd "$PROJECT_ROOT"
  operator_names=$(node .github/actions/semantic-release/components.mjs inventory | yq -r '.[] | select(. != "target-cluster-access")')

  cd "$tmp"
  mkdir -p deploy/bases operators/shared/helm blobs bin
  cp -R "$PROJECT_ROOT/operators/shared/helm/operator-library" operators/shared/helm/
  cp -R "$PROJECT_ROOT/deploy/bases/target-cluster-access" deploy/bases/
  while IFS= read -r name; do
    op=${name%-operator}
    mkdir -p "operators/$op/helm"
    cp -R "$PROJECT_ROOT/operators/$op/helm/$name" "operators/$op/helm/"
    make -s -f "$PROJECT_ROOT/Makefile" helm-package OPERATOR="$op" CHART_VERSION=1.2.3 CHART_APP_VERSION=1.2.3
  done <<< "$operator_names"
  make -s -f "$PROJECT_ROOT/Makefile" helm-package-target-cluster CHART_VERSION=1.2.3 CHART_APP_VERSION=1.2.3

  cat >bin/crane <<'PY'
#!/usr/bin/env python3
import os, sys
from pathlib import Path
digest = sys.argv[2].split("@")[1]
sys.stdout.buffer.write((Path(os.environ["BLOBS"]) / (sys.argv[1] + digest)).read_bytes())
PY
  export REAL_HELM
  REAL_HELM="$(command -v helm)"
  cat >bin/helm <<'SH'
#!/usr/bin/env bash
for arg in "$@"; do
  [[ "$arg" != --kube-version* ]] || exit 1
done
exec "$REAL_HELM" "$@"
SH
  chmod +x bin/crane bin/helm
  export BLOBS="$tmp/blobs" PATH="$tmp/bin:$PATH"

  cd "$PROJECT_ROOT"
  PYTHONDONTWRITEBYTECODE=1 python3 - "$tmp" <<'PY'
from hashlib import sha256
import json
from pathlib import Path
import runpy
import sys

tmp = Path(sys.argv[1])
assets = runpy.run_path("hack/ci-distribution-assets.py")
pins = {}
for chart in tmp.glob("*-1.2.3.tgz"):
    name = chart.name.removesuffix("-1.2.3.tgz")
    content = chart.read_bytes()
    layer = "sha256:" + sha256(content).hexdigest()
    manifest = json.dumps({"layers": [{"mediaType": assets["CHART_LAYER"], "digest": layer}]}).encode()
    digest = "sha256:" + sha256(manifest).hexdigest()
    (tmp / "blobs" / ("manifest" + digest)).write_bytes(manifest)
    (tmp / "blobs" / ("blob" + layer)).write_bytes(content)
    pins[name] = {"chart": {"repository": "ghcr.io/c5c3/charts/" + name, "digest": digest}, "version": "1.2.3"}
    if name != "target-cluster-access":
        pins[name]["image"] = {"repository": "ghcr.io/c5c3/" + name, "digest": "sha256:" + "a" * 64}
assert pins.keys() == assets["inventory"]()
(tmp / "install.yaml").write_bytes(assets["installation"]({"components": pins, "upstream": {}}))
PY

  python3 hack/ci-render-distribution.py "$tmp/install.yaml"
  for blob in "$BLOBS"/blob*; do
    echo invalid >> "$blob"
  done
  run python3 hack/ci-render-distribution.py "$tmp/install.yaml"
  assert_nonzero_exit "corrupt chart bytes fail rendering" "$status"
  assert_contains "the failure identifies the chart digest mismatch" "$output" "incorrect chart bytes"
}

@test "the release job reads candidate packages after candidate selection and publication" {
  assert_eq "release has read-only registry access" read \
    "$(yq -r '.jobs.github-release.permissions.packages' "$CI_YAML")"
  assert_eq "release depends on both candidate jobs" candidate-state,candidate-components \
    "$(yq -r '.jobs.github-release.needs | join(",")' "$CI_YAML")"
}

@test "candidates verify Syft before scanning and reuse signed SBOMs on retry" {
  python3 - "$CI_YAML" <<'PY'
import json, subprocess, sys
steps = json.loads(subprocess.check_output(["yq", "-o=json", ".jobs.github-release.steps", sys.argv[1]]))
restore = next(s for s in steps if s.get("with", {}).get("pattern") == "candidate-sboms")
syft = next(s for s in steps if s.get("id") == "syft")
prepare = next(s for s in steps if "ci-distribution-assets.py" in s.get("run", ""))
save = next(s for s in steps if s.get("with", {}).get("name") == "candidate-sboms")
publish = next(s for s in steps if "publish.mjs" in s.get("run", ""))
assert steps.index(restore) < steps.index(syft) < steps.index(prepare) < steps.index(save) < steps.index(publish)
assert restore["if"] == "inputs.distribution == 'candidate' && github.run_attempt > 1"
assert restore["with"]["path"] == "assets" and restore["with"]["merge-multiple"]
assert restore["with"]["digest-mismatch"] == "error"
assert syft["if"] == "inputs.distribution == 'candidate' && hashFiles('assets/sboms.tar.gz') == ''"
assert syft["run"].index("sha256sum --check --strict") < syft["run"].index("tar -xzf syft.tar.gz")
assert save["if"] == "steps.syft.outcome == 'success'"
assert save["with"]["path"].splitlines() == ["assets/sboms.tar.gz", "assets/sboms.tar.gz.sigstore.json"]
assert publish["run"].index("test -s assets/sboms.tar.gz.sigstore.json") < publish["run"].index("publish.mjs")
PY
}

@test "operator images use the full SHA tag and publish latest on the default branch" {
  assert_eq "operator image tags" $'type=sha,format=long\ntype=raw,value=latest,enable={{is_default_branch}}' \
    "$(yq -r '.jobs.merge-operator-images.steps[] | select(.id == "meta") | .with.tags' "$CI_YAML")"
}
