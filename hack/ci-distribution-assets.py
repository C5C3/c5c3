# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Pin verified components by digest and assemble or promote distribution assets.

Keep each build reproducible and reuse the candidate bundle for stable promotion.
"""

import argparse
import base64
import concurrent.futures
import functools
import gzip
import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tarfile
import tempfile
import threading
from pathlib import Path

LOCK = Path("components.lock.json")
ASSETS = Path("assets")
MANIFEST = "release-manifest.json"
SBOM_ARCHIVE = "sboms.tar.gz"
SBOM_SIGNATURE = SBOM_ARCHIVE + ".sigstore.json"
SBOM_FILES = (SBOM_ARCHIVE, SBOM_SIGNATURE)
SUMS = "SHA256SUMS"
FILES = {LOCK.name, MANIFEST, *SBOM_FILES, "install.yaml", "COMPONENTS.md", "RELEASE_NOTES.md"}
TARGET = "target-cluster-access"
RELEASES = Path("deploy/bases/operators/releases")
NAMESPACES = RELEASES.parent / "namespaces.yaml"
OPENBAO = Path("deploy/bases/operators/sources/openbao-operator.yaml")
HELPERS = ("init", "backup", "upgrade")
OPENBAO_IMAGES = {"image": "openbao-operator", **{key: "openbao-" + key for key in HELPERS}}
SHA = r"[0-9a-f]{40}"
DIGEST = r"sha256:[0-9a-f]{64}"
VERSION = r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}"
ISSUER = "https://token.actions.githubusercontent.com"
WORKFLOWS = "https://github.com/C5C3/c5c3/.github/workflows/"
COMPONENT_SIGNER = (re.escape(WORKFLOWS + "component-release.yaml@refs/heads/")
                    + r"release/(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
CHART_LAYER = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
COSIGN_LOCK = threading.Lock()


def require(ok, message):
    if not ok:
        raise ValueError(message)


def run(*args, data=None):
    return subprocess.check_output(args, input=data)


def yaml_file(path):
    return json.loads(run("yq", "-o=json", ".", path))


def encoded(data):
    return (json.dumps(data, indent=2, sort_keys=True) + "\n").encode()


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def inventory():
    return set(json.loads(run("node", ".github/actions/semantic-release/components.mjs", "inventory")))


@functools.cache
def oci_manifest(ref):
    # Signature verification and SBOM selection use the same digest-pinned index.
    return json.loads(run("crane", "manifest", ref))


def verify_signature(ref, revision, identity):
    args = ["cosign", "verify", "--certificate-identity-regexp", "^" + identity + "$",
            "--certificate-oidc-issuer", ISSUER, "--certificate-github-workflow-sha", revision]
    # Cosign writes and reads back root.json in the workers' shared TUF
    # cache. Serialize those subprocesses while keeping registry reads parallel.
    with COSIGN_LOCK:
        run(*args, ref)


def signing_revision(ref, identity):
    # A digest can also carry PR signatures. Only the release workflow
    # supplies a candidate SHA. Cosign authenticates it in verify_signature.
    revisions = set()
    signatures = run("cosign", "download", "signature", ref).splitlines()
    for raw in signatures:
        cert = json.loads(raw).get("verificationMaterial", {}).get("certificate", {}).get("rawBytes")
        if cert:
            metadata = run("openssl", "x509", "-inform", "DER", "-noout", "-text",
                           data=base64.b64decode(cert)).decode()
            match = re.search(r"1\.3\.6\.1\.4\.1\.57264\.1\.3:\s*(" + SHA + r")\b", metadata)
            if match and any(re.fullmatch(identity, uri) for uri in re.findall(r"\bURI:([^,\s]+)", metadata)):
                revisions.add(match[1])
    require(len(revisions) == 1, f"Expected one GitHub release signing revision for {ref}")
    return revisions.pop()


def resolve(repository, version, kind, identity, pin=None, *, expected_revision=None, images=None):
    """Capture a signed tag by digest, or recheck the digest and revision in an existing pin."""
    tag = f"{repository}:{version}"
    actual = run("crane", "digest", tag).decode().strip()
    require(re.fullmatch(DIGEST, actual), f"Invalid registry digest for {tag}")
    if pin is not None:
        require(pin.get("repository") == repository and actual == pin.get("digest"),
                f"Repository or digest differs for {tag}: registry returned {actual}")
    ref = f"{repository}@{actual}"
    manifest = oci_manifest(ref)
    annotation = manifest.get("annotations", {}).get("org.opencontainers.image.revision")
    if pin is None:
        revision = expected_revision or annotation or signing_revision(ref, identity)
    else:
        revision = pin.get("revision")
    require(isinstance(revision, str) and re.fullmatch(SHA, revision), f"Invalid revision for {tag}")
    if expected_revision is not None:
        require(revision == expected_revision, f"Image revision differs from the chart for {tag}")
    if annotation or identity == COMPONENT_SIGNER:
        require(annotation == revision, f"Source revision differs for {ref}")
    verify_signature(ref, revision, identity)
    if kind == "chart":
        require(manifest["config"]["mediaType"] == "application/vnd.cncf.helm.config.v1+json"
                and len([x for x in manifest["layers"] if x["mediaType"] == CHART_LAYER]) == 1,
                f"Expected a Helm OCI chart at {ref}")
        metadata = json.loads(run("crane", "blob", repository + "@" + manifest["config"]["digest"]))
        require(metadata["name"] == repository.split("/")[-1] and metadata["version"] == version,
                f"Chart metadata differs for {tag}")
        if images is not None:
            declared = metadata.get("annotations", {}).get("artifacthub.io/images")
            require(declared, f"Missing artifacthub.io/images for {tag}")
            entries = json.loads(run("yq", "-o=json", ".", "-", data=declared.encode()))
            expected = {name: f"{repo}:{version}" for name, repo in images.items()}
            require(len(entries) == len(expected) and {i["name"]: i["image"] for i in entries} == expected,
                    f"Review the image list in {tag}: {declared}")
    return {"repository": repository, "revision": revision, "digest": actual}


def owned(name, selected):
    version = selected["version"]
    require(re.fullmatch(VERSION, version), f"Expected a stable component version for {name}")
    kinds = {"chart": f"ghcr.io/c5c3/charts/{name}"}
    if name != TARGET:
        kinds["image"] = f"ghcr.io/c5c3/{name}"
    require(set(selected) == {"version", *kinds}, f"Wrong artifact set for {name}")
    result = {"version": version}
    for kind, repo in kinds.items():
        result[kind] = resolve(repo, version, kind, COMPONENT_SIGNER, selected[kind])
    require(result == selected, f"Unexpected artifact fields in the pin for {name}:{version}")
    source = result["chart"]["revision"]
    if "image" in result:
        require(source == result["image"]["revision"], f"Chart and image source commits differ for {name}:{version}")
    tag = f"refs/tags/{name}-v{version}"
    require(run("git", "rev-parse", "--verify", tag + "^{commit}").decode().strip() == source,
            f"Component tag differs from signed source revision: {tag}")
    return result


def openbao(selected=None):
    source = yaml_file(OPENBAO)["spec"]
    version = source["ref"]["tag"]
    require(re.fullmatch(DIGEST, source["ref"].get("digest", "")), "Expected an OpenBao chart digest")
    repository = source["url"].removeprefix("oci://")
    require(repository == "ghcr.io/kubebao/charts/openbao-operator", "Unexpected OpenBao chart repository")
    images = {name: f"ghcr.io/kubebao/{name}" for name in OPENBAO_IMAGES.values()}
    identity = re.escape("https://github.com/kubebao/openbao-operator/.github/workflows/"
                         f"release.yml@refs/tags/{version}")
    result = {"version": version, "chart": resolve(repository, version, "chart", identity,
                                                   None if selected is None else selected["chart"], images=images)}
    require(result["chart"]["digest"] == source["ref"]["digest"], "OpenBao digest differs from deployment")
    image_signer = re.escape("https://github.com/kubebao/openbao-operator/.github/workflows/"
                             f"reusable-build.yml@refs/tags/{version}")
    # Verify every image against the release that signed the pinned chart.
    for key, name in OPENBAO_IMAGES.items():
        result[key] = resolve(images[name], version, "image", image_signer,
                              None if selected is None else selected[key],
                              expected_revision=result["chart"]["revision"])
    return result


def verify_lock(lock):
    require(lock.keys() == {"schemaVersion", "components", "upstream"}, "Unexpected lock fields")
    components = lock["components"]
    require(lock["schemaVersion"] == 1 and components.keys() == inventory(),
            "Expected exactly the owned component inventory")
    require(lock["upstream"].keys() == {"openbao-operator"}, "Expected the reviewed upstream inventory")
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        checks = [pool.submit(owned, name, pin) for name, pin in components.items()]
        for check in checks:
            check.result()
    require(openbao(lock["upstream"]["openbao-operator"]) == lock["upstream"]["openbao-operator"],
            "Upstream pin differs from deployment")


def capture_upstream(check_only):
    """Test the same signed pins on PRs and before publishing any components."""
    upstream = {"openbao-operator": openbao()}
    subprocess.run([sys.executable, "hack/ci-render-distribution.py", "/dev/stdin"],
                   input=installation({"components": {}, "upstream": upstream}), check=True)
    if not check_only:
        plan = json.loads(Path("release-plan.json").read_bytes())
        plan["upstream"] = upstream
        Path("release-plan.json").write_bytes(encoded(plan))


def release_path(name):
    if name == "c5c3-operator":
        return Path("deploy/bases/controlplane-operator/helmrelease.yaml")
    return RELEASES / f"{name}.yaml"


def release_input(name, release):
    """Keep only the HelmRelease settings that survive pinning."""
    spec = release["spec"]
    spec.pop("chart", None)
    spec["chartRef"] = {"kind": "OCIRepository", "name": name, "namespace": "flux-system"}
    spec["valuesFrom"] = [v for v in spec.get("valuesFrom", [])
                          if v["name"] not in ("operator-image-digests", f"{name}-image-digest")]
    if not spec["valuesFrom"]:
        del spec["valuesFrom"]
    values = spec.setdefault("values", {})
    image = values.setdefault("image", {})
    for key in ("repository", "tag", "digest"):
        image.pop(key, None)
    if name == "openbao-operator":
        values.pop("helperImages", None)
    return release


def release_namespaces(raw, required):
    definitions = json.loads(run("yq", "eval-all", "-o=json", "[.]", "-", data=raw))
    return [ns for ns in definitions if ns["kind"] == "Namespace" and ns["metadata"]["name"] in required]


def installation_changes():
    """Print the commits that change deployment inputs used by installation()."""
    paths = {release_path(n): n for n in (inventory() - {TARGET}) | {"openbao-operator"}}

    def read(path, blob):
        raw = run("git", "cat-file", "blob", blob)
        if path == NAMESPACES:
            required = {yaml_file(p)["metadata"]["namespace"] for p in paths if p.exists()}
            return release_namespaces(raw, required)
        doc = json.loads(run("yq", "-o=json", ".", "-", data=raw))
        if path == OPENBAO:
            spec = doc["spec"]
            return spec["url"], spec["ref"]["tag"], spec["ref"]["digest"]
        return release_input(paths[path], doc)

    # Raw diff records give both blob IDs without checking out historical code.
    diff = run("git", "diff-tree", "--stdin", "--root", "-r", "-m", "--first-parent",
               "--raw", "--no-abbrev", "--no-renames", "--format=%x00%H", "--", OPENBAO, NAMESPACES,
               *paths, data=sys.stdin.buffer.read())
    for entry in diff.decode().split("\0")[1:]:
        commit, *changes = entry.splitlines()
        for line in filter(None, changes):
            _, _, old, new, status, file = line.split()
            if status != "M" or read(Path(file), old) != read(Path(file), new):
                print(commit)
                break


def installation(lock):
    items = []
    for name, pin in sorted((lock["components"] | lock["upstream"]).items()):
        chart = pin["chart"]
        source = {"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
                  "metadata": {"name": name, "namespace": "flux-system"},
                  "spec": {"interval": "30m", "url": "oci://" + chart["repository"],
                           "ref": {"digest": chart["digest"]},
                           "layerSelector": {"mediaType": CHART_LAYER, "operation": "copy"}}}
        items.append(source)
        if name == TARGET:
            # Each target cluster supplies its own placement namespaces.
            # The management inventory exposes the chart for that separate install.
            continue
        release = release_input(name, yaml_file(release_path(name)))
        values = release["spec"]["values"]
        values["image"].update(repository=pin["image"]["repository"], tag=pin["version"],
                               digest=pin["image"]["digest"])
        if name == "openbao-operator":
            values["helperImages"] = {key: pin[key]["repository"] + "@" + pin[key]["digest"] for key in HELPERS}
        items.append(release)
    required = {item["metadata"]["namespace"] for item in items if item["kind"] == "HelmRelease"}
    namespaces = release_namespaces(NAMESPACES.read_bytes(), required)
    require({ns["metadata"]["name"] for ns in namespaces} == required, "Missing release namespace")
    return encoded({"apiVersion": "v1", "kind": "List", "items": namespaces + items})


def component_list(lock, install):
    releases = [r for r in json.loads(install)["items"] if r["kind"] == "HelmRelease"]
    dependencies = {(dep.get("namespace", r["metadata"]["namespace"]), dep["name"])
                    for r in releases for dep in r["spec"].get("dependsOn", [])}
    selected = {(r["metadata"]["namespace"], r["metadata"]["name"]) for r in releases}
    prerequisites = ", ".join(f"`{ns}/{name}`" for ns, name in sorted(dependencies - selected))
    lines = ["# Selected components", "",
             "Install Flux with its source and Helm controllers, K-ORC for the control plane, and "
             f"the following prerequisite Helm releases: {prerequisites}. Apply the management "
             "inventory with `kubectl apply -f install.yaml`. Stand-alone consumers can use the "
             "same pinned chart and image independently. The configuredWorkloadSeries in release-manifest.json "
             "lists repository source inputs for OpenStack workloads. Workload image selection and "
             "compatibility qualification are separate from installing these operators.", "",
             "| Component | Version | Artifact | Immutable reference | Source revision |",
             "| --- | --- | --- | --- | --- |"]
    for name, pin in sorted((lock["components"] | lock["upstream"]).items()):
        for kind in ("chart", *OPENBAO_IMAGES):
            if kind in pin:
                art = pin[kind]
                lines.append(f"| {name} | {pin['version']} | {kind} | "
                             f"`{art['repository']}@{art['digest']}` | `{art['revision']}` |")
    target = lock["components"][TARGET]["chart"]
    lines += ["", "On each registered target cluster, supply your placement namespaces in a values "
              "file and install the access chart separately:", "", "```sh",
              f"chart={target['repository']}", f"manifest={target['digest']}",
              "layer=$(crane manifest \"$chart@$manifest\" | jq -er "
              "'first(.layers[] | select(.mediaType == \"application/vnd.cncf.helm.chart.content.v1.tar+gzip\") | .digest)')",
              "crane blob \"$chart@$layer\" > target-cluster-access.tgz",
              "helm upgrade --install target-cluster-access ./target-cluster-access.tgz -f target-values.yaml", "```", ""]
    return "\n".join(lines).encode()


def write_assets(content):
    ASSETS.mkdir(exist_ok=True)
    require(not (set(p.name for p in ASSETS.iterdir()) - content.keys()), "Unexpected distribution assets")
    for name, data in content.items():
        (ASSETS / name).write_bytes(data)


def checksums(content, commit):
    return (f"# Source commit {commit}\n" + "".join(
        f"{digest(data)[7:]}  {name}\n" for name, data in sorted(content.items()))).encode()


def sbom_index(lock):
    """Link each SBOM to a platform manifest in its signed image index."""
    images = {name: pin["image"] for name, pin in lock["components"].items() if name != TARGET}
    upstream = lock["upstream"]["openbao-operator"]
    images.update({name: upstream[key] for key, name in OPENBAO_IMAGES.items()})
    result = {}
    for name, image in images.items():
        ref = image["repository"] + "@" + image["digest"]
        manifests = oci_manifest(ref)["manifests"]
        for arch in ("amd64", "arm64"):
            children = [m["digest"] for m in manifests if m.get("platform", {}).get("os") == "linux"
                        and m["platform"].get("architecture") == arch]
            require(len(children) == 1 and re.fullmatch(DIGEST, children[0]),
                    f"Expected one linux/{arch} manifest in {ref}")
            path = f"sboms/sbom-{name}-linux-{arch}.cyclonedx.json"
            result[path] = {"image": ref, "platform": "linux/" + arch,
                            "subject": image["repository"] + "@" + children[0]}
    return result


def check_sbom(bom, subject):
    component = bom["metadata"]["component"]
    require(bom["bomFormat"] == "CycloneDX" and bom["specVersion"]
            and isinstance(bom.get("components"), list) and bom["components"]
            and component["type"] == "container"
            and component["name"] + "@" + component["version"] == subject,
            f"Expected a CycloneDX image SBOM for {subject}")


def scan_image(entry):
    subject = entry["subject"]
    print(f"Generating {entry['platform']} SBOM for {subject}", flush=True)
    bom = json.loads(run("syft", "scan", "registry:" + subject, "--platform", entry["platform"],
                         "--output", "cyclonedx-json"))
    check_sbom(bom, subject)
    # Omit Syft's per-scan UUID and timestamp for reproducible output.
    bom.pop("serialNumber", None)
    bom["metadata"].pop("timestamp", None)
    return encoded(bom)


def sbom_archive(index):
    # Fix the order, gzip settings and member metadata across publication retries.
    compressed = io.BytesIO()
    with gzip.GzipFile(fileobj=compressed, mode="wb", mtime=0, compresslevel=9) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as archive:
            for path, entry in sorted(index.items()):
                data = scan_image(entry)
                member = tarfile.TarInfo(path)
                member.size = len(data)
                archive.addfile(member, io.BytesIO(data))
    return compressed.getvalue()


def verify_sbom_signature(directory, tag, commit):
    # Derive the signer from the planned release series, never from the bundle.
    major, minor, _ = tag.removeprefix("v").split(".", 2)
    ref = f"refs/heads/release/{major}.{minor}"
    run("cosign", "verify-blob", "--bundle", directory / SBOM_SIGNATURE,
        "--certificate-identity", WORKFLOWS + "ci.yaml@" + ref, "--certificate-oidc-issuer", ISSUER,
        "--certificate-github-workflow-repository", "C5C3/c5c3", "--certificate-github-workflow-ref", ref,
        "--certificate-github-workflow-trigger", "workflow_dispatch",
        "--certificate-github-workflow-sha", commit, directory / SBOM_ARCHIVE)


def verify_sbom_archive(data, index):
    # Read each expected regular file once, without extracting paths to disk.
    remaining = dict(index)
    with tarfile.open(fileobj=io.BytesIO(gzip.decompress(data)), mode="r:") as archive:
        for member in archive:
            require(member.isfile() and member.name in remaining,
                    f"Unexpected or duplicate SBOM archive member: {member.name}")
            entry = remaining.pop(member.name)
            check_sbom(json.load(archive.extractfile(member)), entry["subject"])
    require(not remaining, f"Missing SBOM archive members: {sorted(remaining)}")


def candidate_sboms(index, tag, commit):
    # A fresh keyless signature would change SHA256SUMS on a publication retry.
    restored = any((ASSETS / name).exists() for name in SBOM_FILES)
    with tempfile.TemporaryDirectory() as tmp:
        directory = ASSETS if restored else Path(tmp)
        archive = directory / SBOM_ARCHIVE
        bundle = directory / SBOM_SIGNATURE
        if restored:
            require(archive.is_file() and bundle.is_file(), "Incomplete signed SBOM artifact")
        else:
            archive.write_bytes(sbom_archive(index))
            run("cosign", "sign-blob", "--yes", "--bundle", bundle, archive)
        verify_sbom_signature(directory, tag, commit)
        files = {name: (directory / name).read_bytes() for name in SBOM_FILES}
        if restored:
            verify_sbom_archive(files[SBOM_ARCHIVE], index)
        return files


def verified_manifest(lock_bytes, tag, commit):
    lock = json.loads(lock_bytes)
    verify_lock(lock)
    series = {}
    for path in sorted(Path("releases").glob("*/source-refs.yaml")):
        series[path.parent.name] = {"sourceRefs": yaml_file(path), "sourceFile": path.as_posix(),
                                    "sourceFileDigest": digest(path.read_bytes())}
    return {**lock, "candidate": tag, "sourceRevision": commit,
            "lockDigest": digest(lock_bytes), "installation": "install.yaml",
            "sbomArchive": SBOM_ARCHIVE, "sbomSignature": SBOM_SIGNATURE, "sboms": sbom_index(lock),
            "configuredWorkloadSeries": series}


def candidate(tag, commit):
    plan = json.loads(Path("release-plan.json").read_bytes())
    require(plan["nextRelease"]["gitHead"] == commit and plan["nextRelease"]["gitTag"] == tag,
            "Candidate checkout differs from the saved plan")
    lock = {"schemaVersion": 1, "components": plan["components"], "upstream": plan["upstream"]}
    lock_bytes = encoded(lock)
    manifest = verified_manifest(lock_bytes, tag, commit)
    install = installation(lock)
    content = {LOCK.name: lock_bytes, MANIFEST: encoded(manifest), "install.yaml": install,
               "COMPONENTS.md": component_list(lock, install), "RELEASE_NOTES.md": plan["nextRelease"]["notes"].encode()}
    content.update(candidate_sboms(manifest["sboms"], tag, commit))
    content[SUMS] = checksums(content, commit)
    write_assets(content)


def stable(tag, commit):
    """Promote the highest numbered RC for this version using its published asset bytes."""
    tags = run("git", "tag", "--list", f"{tag}-rc.*").decode().splitlines()
    candidates = [t for t in tags if re.fullmatch(re.escape(tag) + r"-rc\.[1-9][0-9]*", t)]
    require(candidates, f"No candidate for {tag}")
    # Choose the RC across all commits first. Choosing only among tags at
    # this commit would allow promotion of an older RC after a newer one shipped.
    rc = max(candidates, key=lambda t: int(t.rsplit(".", 1)[1]))
    plan = json.loads(Path("release-plan.json").read_bytes())
    require(plan["candidateTag"] == rc, f"Only the highest candidate {rc} can become {tag}")
    require(plan["nextRelease"]["gitTag"] == tag and plan["nextRelease"]["gitHead"] == commit,
            "Stable checkout differs from the saved plan")
    require(run("git", "rev-parse", f"{rc}^{{commit}}").decode().strip() == commit,
            f"{rc} points to a different source commit")
    release = json.loads(run("gh", "release", "view", rc, "--json", "isDraft,isPrerelease,assets"))
    require(not release["isDraft"] and release["isPrerelease"], f"{rc} must be a published prerelease")
    assets = {a["name"]: a["digest"] for a in release["assets"]}
    require(assets.keys() == FILES | {SUMS} and len(assets) == len(release["assets"]),
            f"Unexpected candidate asset set for {rc}")
    with tempfile.TemporaryDirectory() as tmp:
        run("gh", "release", "download", rc, "--dir", tmp)
        content = {name: (Path(tmp) / name).read_bytes() for name in assets}
        require(all(digest(content[n]) == d for n, d in assets.items()), "Candidate asset digest differs")
        verify_sbom_signature(Path(tmp), rc, commit)
    # GitHub reports a digest for each uploaded file. The candidate's own
    # checksum file binds the generated lock and bundle to the tested commit.
    sums = content.pop(SUMS)
    require(sums == checksums(content, commit), "Candidate checksums or source commit differ")
    # The checkout is the tested RC, so every manifest field is reproducible.
    manifest = verified_manifest(content[LOCK.name], rc, commit)
    require(json.loads(content[MANIFEST]) == manifest, "Candidate manifest differs from the verified release inputs")
    verify_sbom_archive(content[SBOM_ARCHIVE], manifest["sboms"])
    write_assets({**content, SUMS: sums})
    with Path(os.environ["GITHUB_ENV"]).open("a", encoding="utf-8") as env:
        env.write(f"CANDIDATE_TAG={rc}\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    commands.add_parser("installation-changes", help="filter commit hashes from stdin")
    capture = commands.add_parser("capture-upstream", help="verify and render the upstream chart")
    capture.add_argument("--check-only", action="store_true", help="leave the candidate plan untouched")
    for action in ("verify", "candidate", "stable"):
        commands.add_parser(action)
    args = parser.parse_args()
    try:
        if args.mode == "installation-changes":
            installation_changes()
        elif args.mode == "capture-upstream":
            capture_upstream(args.check_only)
        elif args.mode == "verify":
            verify_lock(json.loads(LOCK.read_bytes()))
        else:
            commit = (run("git", "rev-parse", "HEAD").decode().strip()
                      if args.mode == "stable" else os.environ["GITHUB_SHA"])
            version = os.environ["EXPECTED_VERSION"]
            require(re.fullmatch(SHA, commit), "Expected full distribution source SHA")
            suffix = r"-rc\.[1-9][0-9]*" if args.mode == "candidate" else ""
            require(re.fullmatch(VERSION + suffix, version), f"Invalid {args.mode} version")
            (candidate if args.mode == "candidate" else stable)("v" + version, commit)
    except (ValueError, KeyError, OSError, EOFError, tarfile.TarError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error)) from error
