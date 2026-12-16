#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Render the execution times of integration and e2e tests by task.

Reads two kinds of input and renders them as one Markdown or HTML report:

``go test -v`` logs (any file not ending in ``.xml``)
    The test and subtest durations of the ``--- PASS/FAIL/SKIP: <name> (<s>s)``
    lines, grouped by the package of the closing ``ok``/``FAIL`` line, and the
    tasks of the ``[timing] <task>: <seconds>s`` lines that
    internal/common/testutil/timing logs, attributed to the test that logged
    them through the ``=== RUN/CONT/NAME`` framing of the -v output.
    ``make test-integration`` keeps one such log per operator under
    ``_output/test-timing/``.

Chainsaw JUnit reports (``*.xml``)
    JUNIT-STEP holds one ``<testsuite package="<dir>">`` per test with one
    testcase per step; JUNIT-OPERATION one testcase ``<step> / <operation>``
    per operation, grouped here into steps; JUNIT-TEST, and any other JUnit
    report, one testcase per test without tasks. The e2e suites write them to
    ``_output/reports/``.

A directory argument is searched recursively for ``*.log`` and ``*.xml`` files.
For each source the report lists the slowest tests, the task totals by task
name and, per test, its tasks in the order they ran. Tasks nest (a wait inside
a setup) and overlap with their test, so their durations do not add up.

Usage: test-timing-report.py [--format md|html] [--output FILE] [--top N]
                             [--title TITLE] PATH...

Exit codes: 0 the report was written, also when the inputs hold no timing;
2 an input is missing or no readable report, reported as ``ERROR: ...`` on
stderr. Only the standard library is used.
"""

from __future__ import annotations

import argparse
import html
import os
import re
import sys
import xml.etree.ElementTree as ET
from dataclasses import dataclass, field

EXIT_OK = 0
EXIT_INPUT = 2

INTEGRATION = "integration"
E2E = "e2e"

PASS = "pass"
FAIL = "fail"
SKIP = "skip"
UNKNOWN = "unknown"

RE_FRAME = re.compile(r"^=== (RUN|CONT|NAME|PAUSE)\s+(\S+)\s*$")
RE_RESULT = re.compile(r"^\s*--- (PASS|FAIL|SKIP): (\S+) \(([0-9.]+)s\)")
RE_TIMING = re.compile(r"\[timing\] (.+): ([0-9]+(?:\.[0-9]+)?)s\s*$")
# "ok  \t<pkg>\t1.2s", "ok  \t<pkg>\t(cached)", "FAIL\t<pkg> [build failed]".
RE_PACKAGE = re.compile(r"^(ok  |FAIL)\t(\S+)(?:\t([0-9.]+)s)?")


@dataclass
class Node:
    """A timed test, subtest, step, operation, or task."""

    name: str
    kind: str
    seconds: float | None = None
    status: str = UNKNOWN
    children: list[Node] = field(default_factory=list)

    @property
    def label(self) -> str:
        """The name without its parent test, for a go subtest."""
        return self.name.rpartition("/")[2] if self.kind == "subtest" else self.name

    def walk(self, depth: int = 0):
        """Yield (depth, node) for every descendant in run order."""
        for child in self.children:
            yield depth, child
            yield from child.walk(depth + 1)


@dataclass
class Group:
    """The tests of one go package or one chainsaw report."""

    source: str
    name: str
    seconds: float | None = None
    status: str = UNKNOWN
    tests: list[Node] = field(default_factory=list)


@dataclass
class TestRef:
    """A top-level test and the group it ran in."""

    group: Group
    test: Node


class InputError(Exception):
    """An input is missing or no readable report."""


# ---------------------------------------------------------------------------
# go test -v logs
# ---------------------------------------------------------------------------


def parse_go_log(path: str) -> list[Group]:
    """Return one group per package of a go test -v log."""
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            lines = f.read().splitlines()
    except OSError as exc:
        raise InputError(f"{path} is not readable: {exc}") from exc

    groups: list[Group] = []
    nodes: dict[str, Node] = {}
    roots: list[Node] = []
    current: str | None = None

    def node(name: str) -> Node:
        if name in nodes:
            return nodes[name]
        parent_name, _, _ = name.rpartition("/")
        created = Node(name=name, kind="subtest" if parent_name else "test")
        nodes[name] = created
        if parent_name:
            node(parent_name).children.append(created)
        else:
            roots.append(created)
        return created

    def close(package: str, status: str, seconds: float | None) -> None:
        nonlocal nodes, roots, current
        if roots:
            groups.append(Group(INTEGRATION, package, seconds, status, roots))
        nodes, roots, current = {}, [], None

    for line in lines:
        frame = RE_FRAME.match(line)
        if frame:
            if frame.group(1) != "PAUSE":
                current = frame.group(2)
                node(current)
            continue
        result = RE_RESULT.match(line)
        if result:
            done = node(result.group(2))
            done.status = {"PASS": PASS, "FAIL": FAIL, "SKIP": SKIP}[result.group(1)]
            done.seconds = float(result.group(3))
            continue
        timing = RE_TIMING.search(line)
        if timing and current is not None:
            node(current).children.append(
                Node(timing.group(1), "task", float(timing.group(2)), PASS)
            )
            continue
        package = RE_PACKAGE.match(line)
        if package:
            status = PASS if package.group(1).strip() == "ok" else FAIL
            seconds = float(package.group(3)) if package.group(3) else None
            close(package.group(2), status, seconds)
    # A log cut short (a killed job) still shows what ran.
    close(f"{os.path.basename(path)} (incomplete)", UNKNOWN, None)
    return groups


# ---------------------------------------------------------------------------
# chainsaw JUnit reports
# ---------------------------------------------------------------------------


def seconds_of(element: ET.Element) -> float | None:
    try:
        return float(element.get("time") or "")
    except ValueError:
        return None


def testcase_status(testcase: ET.Element) -> str:
    tags = {child.tag for child in testcase}
    if tags & {"failure", "error"}:
        return FAIL
    if "skipped" in tags:
        return SKIP
    return PASS


def worst(statuses: list[str]) -> str:
    for status in (FAIL, UNKNOWN, PASS):
        if status in statuses:
            return status
    return SKIP if statuses else UNKNOWN


def parse_junit(path: str) -> list[Group]:
    """Return the group of one JUnit report."""
    try:
        root = ET.parse(path).getroot()
    except (ET.ParseError, OSError) as exc:
        raise InputError(f"{path} is no JUnit report: {exc}") from exc

    name = os.path.splitext(os.path.basename(path))[0]
    group = Group(E2E, name, seconds_of(root))
    for suite in root.iter("testsuite"):
        cases = suite.findall("testcase")
        if suite.get("package") is not None:
            group.tests.append(per_test_suite(suite, cases))
        else:
            # JUNIT-TEST and other JUnit: a testcase is a test.
            for case in cases:
                label = case.get("name") or "-"
                if suite.get("name"):
                    label = f"{label} ({suite.get('name')})"
                group.tests.append(
                    Node(label, "test", seconds_of(case), testcase_status(case))
                )
    group.status = worst([t.status for t in group.tests])
    return [group]


def per_test_suite(suite: ET.Element, cases: list[ET.Element]) -> Node:
    """Turn a JUNIT-STEP or JUNIT-OPERATION testsuite into a test node."""
    test = Node(
        f"{suite.get('name') or '-'} ({suite.get('package')})",
        "test",
        seconds_of(suite),
    )
    operations = cases and all(
        case.get("classname") and " / " in (case.get("name") or "") for case in cases
    )
    if len(cases) == 1 and testcase_status(cases[0]) == SKIP:
        test.status = SKIP
        return test
    if not operations:
        for case in cases:
            test.children.append(
                Node(case.get("name") or "-", "step", seconds_of(case), testcase_status(case))
            )
    else:
        steps: dict[str, Node] = {}
        for case in cases:
            step_name, _, op_name = (case.get("name") or "-").partition(" / ")
            if step_name not in steps:
                steps[step_name] = Node(step_name, "step", 0.0)
                test.children.append(steps[step_name])
            op = Node(
                f"{op_name} ({case.get('classname')})",
                "operation",
                seconds_of(case),
                testcase_status(case),
            )
            steps[step_name].children.append(op)
            steps[step_name].seconds = (steps[step_name].seconds or 0.0) + (op.seconds or 0.0)
        for step in steps.values():
            step.status = worst([op.status for op in step.children])
    test.status = worst([c.status for c in test.children]) if test.children else PASS
    return test


# ---------------------------------------------------------------------------
# Inputs
# ---------------------------------------------------------------------------


def input_files(paths: list[str]) -> list[str]:
    files: list[str] = []
    for path in paths:
        if os.path.isdir(path):
            for directory, _, names in sorted(os.walk(path)):
                files.extend(
                    os.path.join(directory, n)
                    for n in sorted(names)
                    if n.endswith((".log", ".xml"))
                )
        elif os.path.isfile(path):
            files.append(path)
        else:
            raise InputError(f"{path} does not exist")
    return files


def load(paths: list[str]) -> list[Group]:
    groups: list[Group] = []
    for path in input_files(paths):
        if path.endswith(".xml"):
            groups.extend(parse_junit(path))
        else:
            groups.extend(parse_go_log(path))
    return groups


# ---------------------------------------------------------------------------
# Rendering
# ---------------------------------------------------------------------------


def fmt_seconds(seconds: float | None) -> str:
    if seconds is None:
        return "-"
    if seconds < 60:
        return f"{seconds:.1f}s"
    minutes, rest = divmod(seconds, 60)
    if minutes < 60:
        return f"{int(minutes)}m {rest:04.1f}s"
    hours, minutes = divmod(int(minutes), 60)
    return f"{hours}h {minutes:02d}m {int(rest):02d}s"


def by_duration(items, key):
    return sorted(items, key=lambda item: -(key(item) or 0.0))


def limit(items: list, top: int) -> list:
    return items if top <= 0 else items[:top]


@dataclass
class Section:
    """The tables one source (integration or e2e) renders."""

    title: str
    task_label: str
    groups: list[Group]
    tests: list[TestRef]
    totals: list[tuple[str, int, float, float]]


def sections(groups: list[Group]) -> list[Section]:
    result = []
    for source, title, task_label in (
        (INTEGRATION, "Integration tests (go test)", "Task or subtest"),
        (E2E, "E2E tests (chainsaw)", "Step or operation"),
    ):
        selected = [g for g in groups if g.source == source]
        if not selected:
            continue
        tests = [TestRef(g, t) for g in selected for t in g.tests]
        totals: dict[str, list[float]] = {}
        for ref in tests:
            for _, n in ref.test.walk():
                if n.seconds is not None:
                    totals.setdefault(f"{n.kind}: {n.label}", []).append(n.seconds)
        rows = [(name, len(v), sum(v), max(v)) for name, v in totals.items()]
        result.append(
            Section(
                title,
                task_label,
                selected,
                by_duration(tests, lambda r: r.test.seconds),
                sorted(rows, key=lambda r: -r[2]),
            )
        )
    return result


NOTE = (
    "Tasks nest (a wait inside a setup) and overlap with their test, so their "
    "durations do not add up to the test duration."
)

MD_STATUS = {PASS: "✅ pass", FAIL: "❌ fail", SKIP: "⏭️ skip", UNKNOWN: "❔ unknown"}


def md_cell(text: str) -> str:
    return text.replace("|", "\\|").replace("\n", " ")


def render_md(groups: list[Group], top: int, title: str) -> str:
    out = [f"# {title}", ""]
    if not groups:
        out += ["No test timing found.", ""]
        return "\n".join(out)
    out += [NOTE, ""]
    for s in sections(groups):
        out += [f"## {s.title}", ""]
        out += ["| Package or report | Status | Tests | Duration |", "|---|---|---:|---:|"]
        for g in by_duration(s.groups, lambda g: g.seconds):
            out.append(
                f"| `{md_cell(g.name)}` | {MD_STATUS[g.status]} | {len(g.tests)} | {fmt_seconds(g.seconds)} |"
            )
        out += ["", "### Slowest tests", ""]
        out += ["| Test | Package or report | Status | Duration |", "|---|---|---|---:|"]
        for ref in limit(s.tests, top):
            out.append(
                f"| {md_cell(ref.test.name)} | `{md_cell(ref.group.name)}` "
                f"| {MD_STATUS[ref.test.status]} | {fmt_seconds(ref.test.seconds)} |"
            )
        if s.totals:
            out += ["", "### Task totals by name", ""]
            out += [f"| {s.task_label} | Runs | Total | Max |", "|---|---:|---:|---:|"]
            for name, count, total, longest in limit(s.totals, top):
                out.append(f"| {md_cell(name)} | {count} | {fmt_seconds(total)} | {fmt_seconds(longest)} |")
        breakdown = [ref for ref in limit(s.tests, top) if ref.test.children]
        if breakdown:
            out += ["", "### Tasks by test", ""]
            for ref in breakdown:
                out += [
                    "<details>",
                    f"<summary>{html.escape(ref.test.name)} — {fmt_seconds(ref.test.seconds)}</summary>",
                    "",
                    f"| {s.task_label} | Kind | Status | Duration |",
                    "|---|---|---|---:|",
                ]
                for depth, n in ref.test.walk():
                    indent = "&nbsp;&nbsp;&nbsp;&nbsp;" * depth
                    out.append(
                        f"| {indent}{md_cell(n.label)} | {n.kind} "
                        f"| {MD_STATUS[n.status]} | {fmt_seconds(n.seconds)} |"
                    )
                out += ["", "</details>", ""]
        out.append("")
    return "\n".join(out)


HTML_STYLE = """
body { font-family: -apple-system, system-ui, sans-serif; margin: 2rem; color: #1f2328; }
table { border-collapse: collapse; margin: .5rem 0 1.5rem; }
th, td { border: 1px solid #d0d7de; padding: .25rem .6rem; text-align: left; vertical-align: top; }
td.num, th.num { text-align: right; white-space: nowrap; }
.pass { color: #1a7f37; } .fail { color: #cf222e; font-weight: bold; }
.skip, .unknown { color: #6e7781; }
.bar { background: #54aeff; height: .6rem; min-width: 1px; }
.barcell { width: 12rem; }
details { margin: .3rem 0; } summary { cursor: pointer; }
.note { color: #57606a; }
"""


def h(text: str) -> str:
    return html.escape(text)


def html_status(status: str) -> str:
    return f'<span class="{status}">{status}</span>'


def render_html(groups: list[Group], top: int, title: str) -> str:
    out = [
        "<!DOCTYPE html>",
        '<html lang="en"><head><meta charset="utf-8">',
        f"<title>{h(title)}</title><style>{HTML_STYLE}</style></head><body>",
        f"<h1>{h(title)}</h1>",
    ]
    if not groups:
        out += ["<p>No test timing found.</p>", "</body></html>", ""]
        return "\n".join(out)
    out.append(f'<p class="note">{h(NOTE)}</p>')
    for s in sections(groups):
        out.append(f"<h2>{h(s.title)}</h2>")
        out.append(
            '<table><tr><th>Package or report</th><th>Status</th><th class="num">Tests</th>'
            '<th class="num">Duration</th></tr>'
        )
        for g in by_duration(s.groups, lambda g: g.seconds):
            out.append(
                f"<tr><td><code>{h(g.name)}</code></td><td>{html_status(g.status)}</td>"
                f'<td class="num">{len(g.tests)}</td><td class="num">{fmt_seconds(g.seconds)}</td></tr>'
            )
        out.append("</table><h3>Slowest tests</h3>")
        out.append(
            "<table><tr><th>Test</th><th>Package or report</th><th>Status</th>"
            '<th class="num">Duration</th></tr>'
        )
        for ref in limit(s.tests, top):
            out.append(
                f"<tr><td>{h(ref.test.name)}</td><td><code>{h(ref.group.name)}</code></td>"
                f'<td>{html_status(ref.test.status)}</td><td class="num">{fmt_seconds(ref.test.seconds)}</td></tr>'
            )
        out.append("</table>")
        if s.totals:
            out.append("<h3>Task totals by name</h3>")
            out.append(
                f'<table><tr><th>{h(s.task_label)}</th><th class="num">Runs</th>'
                '<th class="num">Total</th><th class="num">Max</th></tr>'
            )
            for name, count, total, longest in limit(s.totals, top):
                out.append(
                    f'<tr><td>{h(name)}</td><td class="num">{count}</td>'
                    f'<td class="num">{fmt_seconds(total)}</td><td class="num">{fmt_seconds(longest)}</td></tr>'
                )
            out.append("</table>")
        breakdown = [ref for ref in limit(s.tests, top) if ref.test.children]
        if breakdown:
            out.append("<h3>Tasks by test</h3>")
            for ref in breakdown:
                whole = ref.test.seconds or max((n.seconds or 0.0) for _, n in ref.test.walk()) or 1.0
                out.append(
                    f"<details><summary>{h(ref.test.name)} — {fmt_seconds(ref.test.seconds)}</summary>"
                    f"<table><tr><th>{h(s.task_label)}</th><th>Kind</th><th>Status</th>"
                    '<th class="num">Duration</th><th>Share of the test</th></tr>'
                )
                for depth, n in ref.test.walk():
                    share = min(100.0, 100.0 * (n.seconds or 0.0) / whole)
                    out.append(
                        f'<tr><td style="padding-left:{0.6 + 1.5 * depth:.1f}rem">'
                        f"{h(n.label)}</td><td>{n.kind}</td>"
                        f'<td>{html_status(n.status)}</td><td class="num">{fmt_seconds(n.seconds)}</td>'
                        f'<td class="barcell"><div class="bar" style="width:{share:.1f}%"></div></td></tr>'
                    )
                out.append("</table></details>")
    out += ["</body></html>", ""]
    return "\n".join(out)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        description="Render the execution times of integration and e2e tests by task."
    )
    parser.add_argument("paths", nargs="+", metavar="PATH",
                        help="go test -v log, chainsaw JUnit report, or a directory of them")
    parser.add_argument("--format", choices=("md", "html"), default="md",
                        help="output format (default: md)")
    parser.add_argument("--output", "-o", metavar="FILE",
                        help="write the report to FILE instead of stdout")
    parser.add_argument("--top", type=int, default=20, metavar="N",
                        help="rows per table and tests broken down; 0 for all (default: 20)")
    parser.add_argument("--title", default="Test execution times",
                        help="report heading")
    args = parser.parse_args(argv)

    try:
        groups = load(args.paths)
    except InputError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return EXIT_INPUT

    render = render_html if args.format == "html" else render_md
    report = render(groups, args.top, args.title)
    if args.output:
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(report)
    else:
        sys.stdout.write(report)
    return EXIT_OK


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
