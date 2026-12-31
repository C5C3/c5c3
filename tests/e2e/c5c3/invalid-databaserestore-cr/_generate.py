#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
"""Generator for the DatabaseRestore invalid-CR Chainsaw fixtures.

Single source of truth for the minimal valid DatabaseRestore scaffold used by
every test in this directory, mirroring the mechanics of
``tests/e2e/c5c3/invalid-sizingprofile-cr/_generate.py``. Each rejection
fixture mutates exactly one aspect of the canonical scaffold, so the
surrounding CR passes every rule OTHER than the one under test and the
admission error is attributable to that rule.

The kind has no webhook. Every rule is a marker or a CEL rule of the CRD. Two
of the CEL rules compare an object with its predecessor, so the two base
fixtures are admitted, and the fixtures after each base update it. Both bases
name a ControlPlane that does not exist, so the controller only waits.

metadata.namespace is absent on purpose: Chainsaw injects the ephemeral one.

Usage:

    # Regenerate all fixtures from this single source of truth.
    python3 _generate.py

    # CI-friendly drift check: exit non-zero if any on-disk fixture diverges
    # from the regenerated content (or an orphan fixture file exists).
    python3 _generate.py --check
"""

from __future__ import annotations

import re
import sys
from dataclasses import dataclass
from pathlib import Path

# Matches every two-digit-prefixed fixture in this directory. Used by the
# orphan-detection sweep in main() so a fixture removed from FIXTURES but left
# on disk is reported as drift (both directions are guarded).
_FIXTURE_FILENAME_PATTERN = re.compile(r"^[0-9]{2}-.+\.yaml$")

LICENSE_HEADER = """\
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""

# Canonical DatabaseRestore scaffold. Placeholders:
#   {name}          metadata.name
#   {controlplane}  spec.controlPlaneRef.name
#   {ref_extra}     further spec.controlPlaneRef fields (indent 4) or ""
#   {services}      the spec.services list in flow style
#   {target_time}   spec.targetTime
#   {mode}          the spec.mode line (indent 2) or ""
SCAFFOLD = """\
apiVersion: c5c3.io/v1alpha1
kind: DatabaseRestore
metadata:
  name: {name}
spec:
  controlPlaneRef:
    name: {controlplane}
{ref_extra}  services: {services}
  targetTime: "{target_time}"
{mode}"""


@dataclass(frozen=True)
class Fixture:
    """One generated fixture (a rejection case or an admitted base)."""

    filename: str
    comment: str
    name: str
    controlplane: str = "cp-invalid-cr-absent"
    ref_extra: str = ""
    services: str = "[keystone, nova]"
    target_time: str = "2026-01-15T12:00:00Z"
    mode: str = ""

    def render(self) -> str:
        body = SCAFFOLD.format(
            name=self.name,
            controlplane=self.controlplane,
            ref_extra=self.ref_extra,
            services=self.services,
            target_time=self.target_time,
            mode=self.mode,
        )
        comment_lines = "".join(f"# {line}\n" for line in self.comment.splitlines())
        return LICENSE_HEADER + comment_lines + body


# The object the immutability fixtures update, and the one the mode fixture does.
_VERIFY_NAME = "restore-immutable"
_RESTORE_NAME = "restore-mode"

FIXTURES: tuple[Fixture, ...] = (
    Fixture(
        filename="00-services-empty.yaml",
        comment=(
            "services: [] names nothing to restore. Rejected by the MinItems marker; the\n"
            "error names `spec.services` and carries `should have at least 1 items`."
        ),
        name="restore-services-empty",
        services="[]",
    ),
    Fixture(
        filename="01-service-unknown.yaml",
        comment=(
            "horizon has no database. Rejected by the Enum marker on DatabaseServiceName;\n"
            "the error names `spec.services[1]` and carries `Unsupported value`."
        ),
        name="restore-service-unknown",
        services="[keystone, horizon]",
    ),
    Fixture(
        filename="02-controlplaneref-namespace.yaml",
        comment=(
            "A controlPlaneRef.namespace. Rejected by the CEL rule on DatabaseRestoreSpec:\n"
            "a restore belongs in the namespace of its ControlPlane."
        ),
        name="restore-foreign-namespace",
        ref_extra="    namespace: openstack\n",
    ),
    Fixture(
        filename="03-verify-base.yaml",
        comment=(
            "The base of the immutability wave: admitted, with the defaults `mode: Verify`\n"
            "and `safetyBackup: Required`."
        ),
        name=_VERIFY_NAME,
    ),
    Fixture(
        filename="04-immutable-controlplaneref.yaml",
        comment=(
            "Another ControlPlane for the base of 03. Rejected by the CEL transition rule on\n"
            "DatabaseRestoreSpec."
        ),
        name=_VERIFY_NAME,
        controlplane="cp-invalid-cr-other",
    ),
    Fixture(
        filename="05-immutable-services.yaml",
        comment=(
            "One service fewer than the base of 03. Rejected by the CEL transition rule on\n"
            "DatabaseRestoreSpec."
        ),
        name=_VERIFY_NAME,
        services="[keystone]",
    ),
    Fixture(
        filename="06-immutable-targettime.yaml",
        comment=(
            "Another targetTime than the base of 03. Rejected by the CEL transition rule on\n"
            "DatabaseRestoreSpec."
        ),
        name=_VERIFY_NAME,
        target_time="2026-01-16T12:00:00Z",
    ),
    Fixture(
        filename="07-restore-base.yaml",
        comment=(
            "The base of the mode wave: admitted. The ControlPlane does not exist, so the\n"
            "controller waits and touches no service."
        ),
        name=_RESTORE_NAME,
        mode="  mode: Restore\n",
    ),
    Fixture(
        filename="08-mode-back-to-verify.yaml",
        comment=(
            "The base of 07 back in mode Verify. Rejected by the CEL transition rule on\n"
            "DatabaseRestoreSpec: a restore that has started cannot be taken back."
        ),
        name=_RESTORE_NAME,
        mode="  mode: Verify\n",
    ),
)


def main() -> int:
    check = "--check" in sys.argv[1:]
    here = Path(__file__).resolve().parent
    drift = False

    for fixture in FIXTURES:
        target = here / fixture.filename
        content = fixture.render()
        if check:
            on_disk = target.read_text(encoding="utf-8") if target.exists() else None
            if on_disk != content:
                print(f"DRIFT: {fixture.filename}")
                drift = True
        else:
            target.write_text(content, encoding="utf-8")
            print(f"wrote {fixture.filename}")

    # Orphan sweep (both directions): a fixture file on disk that is not declared
    # in FIXTURES is drift too.
    declared = {fixture.filename for fixture in FIXTURES}
    for path in sorted(here.iterdir()):
        if not _FIXTURE_FILENAME_PATTERN.match(path.name):
            continue
        if path.name in declared:
            continue
        if check:
            print(f"DRIFT: orphan fixture {path.name} not declared in FIXTURES")
            drift = True
        else:
            path.unlink()
            print(f"removed orphan {path.name}")

    if check and drift:
        print("run `python3 tests/e2e/c5c3/invalid-databaserestore-cr/_generate.py` to regenerate")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
