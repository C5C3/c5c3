# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
# SPDX-License-Identifier: Apache-2.0

"""Test candidate assembly, stable promotion, and frozen release plans with read-only fixtures.

Check asset reuse on promotion and rejection of drift or untrusted artifacts.
"""

import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPT = ROOT / "hack/ci-distribution-assets.py"
RC = "0.9.0-rc.2"
COMMIT = "a" * 40
INVENTORY = Path(".github/actions/semantic-release/components.mjs")
ARCHIVE = "sboms.tar.gz"
SIGNATURE = ARCHIVE + ".sigstore.json"

# The only signing operation in distribution assembly is the candidate archive.
REGISTRY = '''#!/usr/bin/env python3
import base64, json, os, re, sys
from pathlib import Path
cmd, *args = sys.argv
pins = json.loads(Path("registry.json").read_text())
if cmd.endswith("crane"):
    verb, ref = args
    if verb == "digest":
        print(pins[ref]["digest"])
    elif verb == "manifest":
        p = pins[ref]
        annotations = {"org.opencontainers.image.revision":p["revision"]} if "revision" in p else {}
        print(json.dumps({"annotations":annotations, "manifests":p.get("manifests", []),
            "config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":p["config"]},
            "layers":[{"mediaType":"application/vnd.cncf.helm.chart.content.v1.tar+gzip"}]}))
    elif verb == "blob":
        print(json.dumps(pins[ref]))
    else: sys.exit(9)
elif cmd.endswith("syft"):
    import uuid
    verb, ref, platform_flag, platform, output_flag, fmt = args
    assert [verb, platform_flag, output_flag, fmt] == ["scan", "--platform", "--output", "cyclonedx-json"]
    assert ref.startswith("registry:")
    name, version = ref.removeprefix("registry:").split("@")
    if os.environ.get("SYFT_FAIL"): sys.exit(9)
    if os.environ.get("SYFT_WRONG_IMAGE"): version = "sha256:" + "0" * 64
    print(json.dumps({"bomFormat":"CycloneDX", "specVersion":"1.7", "version":1,
        "serialNumber":uuid.uuid4().urn, "metadata":{"timestamp":str(os.getpid()),
            "component":{"type":"container", "name":name, "version":version}},
        "components":[{"type":"library","name":"package-" + platform}]}))
elif cmd.endswith("cosign"):
    if args[0] in ("sign-blob", "verify-blob"):
        import hashlib, uuid
        def option(name):
            return args[args.index("--" + name) + 1]
        bundle = Path(option("bundle"))
        archive = Path(args[-1])
        assert archive.name == "sboms.tar.gz" and bundle.name == "sboms.tar.gz.sigstore.json"
        digest = "sha256:" + hashlib.sha256(archive.read_bytes()).hexdigest()
        with open("blob.log", "a") as log: print(args[0], file=log)
        if args[0] == "sign-blob":
            assert args[1:-1] == ["--yes", "--bundle", str(bundle)]
            if os.environ.get("SIGN_FAIL"): sys.exit(9)
            bundle.write_text(json.dumps({"nonce":uuid.uuid4().hex, "digest":digest,
                "identity":"https://github.com/C5C3/c5c3/.github/workflows/ci.yaml@refs/heads/release/0.9",
                "issuer":"https://token.actions.githubusercontent.com", "sha":os.environ["GITHUB_SHA"]}))
        else:
            signed = json.loads(bundle.read_bytes())
            assert option("certificate-github-workflow-repository") == "C5C3/c5c3"
            assert option("certificate-github-workflow-ref") == "refs/heads/release/0.9"
            assert option("certificate-github-workflow-trigger") == "workflow_dispatch"
            if (os.environ.get("VERIFY_FAIL") or signed["digest"] != digest
                or signed["identity"] != option("certificate-identity")
                or signed["issuer"] != option("certificate-oidc-issuer")
                or signed["sha"] != option("certificate-github-workflow-sha")):
                sys.exit("untrusted SBOM signature")
        sys.exit(0)
    p = pins[args[-1]]
    signatures = p["signatures"] if "signatures" in p else [(p["signer"], p["revision"])]
    if args[:2] == ["download", "signature"]:
        for signer, revision in signatures:
            text = f"URI:{signer}\\n1.3.6.1.4.1.57264.1.3: {revision}"
            cert = {"rawBytes": base64.b64encode(text.encode()).decode()}
            print(json.dumps({"verificationMaterial": {"certificate": cert}}))
        sys.exit(0)
    assert args[0] == "verify" and args[args.index("--certificate-oidc-issuer")+1] == "https://token.actions.githubusercontent.com"
    sha = args[args.index("--certificate-github-workflow-sha")+1]
    identity = args[args.index("--certificate-identity-regexp")+1]
    assert any(sha == revision and re.fullmatch(identity, signer) for signer, revision in signatures)
    if Path("verified.log").exists():
        import fcntl, time
        with open("verified.log", "a") as log:
            # Reject concurrent cache writers. Hold the first write open
            # long enough for the other component workers to reach Cosign.
            fcntl.flock(log, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if log.tell() == 0:
                time.sleep(0.25)
            print(args[-1], file=log)
elif cmd.endswith("openssl"):
    assert args == ["x509", "-inform", "DER", "-noout", "-text"]
    print(sys.stdin.read())
elif cmd.endswith("git"):
    if args[:2] == ["tag","--list"]: print("v0.9.0-rc.1\\nv0.9.0-rc.2")
    elif args == ["rev-parse", "--verify", "refs/tags/keystone-operator-v8.1.2^{commit}"]: print(os.environ.get("COMPONENT_SOURCE",os.environ["GITHUB_SHA"]))
    elif args[:2] == ["rev-parse", "--verify"] and args[2] in ["refs/tags/"+name+"-v0.1.0^{commit}" for name in ("barbican-operator","keystone-operator","target-cluster-access")]: print(os.environ.get("COMPONENT_SOURCE", os.environ["GITHUB_SHA"]))
    elif args == ["rev-parse","HEAD"]: print(os.environ.get("CHECKOUT_SHA", os.environ["GITHUB_SHA"]))
    elif args == ["rev-parse","v0.9.0-rc.2^{commit}"]: print(os.environ["RC_SOURCE"])
    else: sys.exit(9)
elif cmd.endswith("gh"):
    if args == ["release","view","v0.9.0-rc.2","--json","isDraft,isPrerelease,assets"]:
        print(Path("release.json").read_text())
    elif args[:4] == ["release","download","v0.9.0-rc.2","--dir"]:
        from shutil import copyfile
        for path in Path("published").iterdir(): copyfile(path, Path(args[4])/path.name)
    else: sys.exit(9)
'''


def shasum(content):
    return "sha256:" + hashlib.sha256(content).hexdigest()


def checksums(files):
    return (f"# Source commit {COMMIT}\n" + "".join(
        f"{shasum(files[name])[7:]}  {name}\n" for name in sorted(files) if name != "SHA256SUMS")).encode()


class Distribution(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.cwd = Path(self.temp.name)
        # Use a small series and separate fixtures for the signed registry and saved plan.
        def write(path, content):
            path = self.cwd / path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)

        names = ("barbican-operator", "keystone-operator", "target-cluster-access")
        components = {}
        for name in names:
            pin = {"version": "0.1.0"}
            for kind in (["chart"] if name == "target-cluster-access" else ["chart", "image"]):
                prefix = "ghcr.io/c5c3/charts/" if kind == "chart" else "ghcr.io/c5c3/"
                pin[kind] = {"repository": prefix + name, "revision": COMMIT, "digest": shasum((name + kind).encode())}
            components[name] = pin
        upstream_revision = "b" * 40
        upstream = {"openbao-operator": {"version": "0.5.3"}}
        for kind, repository in (("chart", "charts/openbao-operator"), ("image", "openbao-operator"),
                                 ("init", "openbao-init"), ("backup", "openbao-backup"), ("upgrade", "openbao-upgrade")):
            upstream["openbao-operator"][kind] = {"repository": "ghcr.io/kubebao/" + repository,
                                                  "revision": upstream_revision, "digest": shasum(kind.encode())}
        self.pins = {"schemaVersion": 1, "components": components, "upstream": upstream}
        write(INVENTORY, "console.log(JSON.stringify(" + json.dumps(names) + "))")
        bases = Path("deploy/bases/operators")
        source = bases / "sources/openbao-operator.yaml"
        upstream_chart = upstream["openbao-operator"]["chart"]
        write(source, json.dumps({"spec": {"url": "oci://" + upstream_chart["repository"],
                                           "ref": {"tag": "0.5.3", "digest": upstream_chart["digest"]}}}))
        write(bases / "namespaces.yaml", json.dumps({"kind": "Namespace", "metadata": {"name": "test"}}))
        for name in ("barbican-operator", "keystone-operator", "openbao-operator"):
            write(bases / f"releases/{name}.yaml", json.dumps({
                "kind": "HelmRelease", "metadata": {"name": name, "namespace": "test"}, "spec": {},
            }))
        # The default deploy path takes keystone-operator's chart from main through a GitRepository.
        write(bases / "releases/keystone-operator.yaml", json.dumps({
            "kind": "HelmRelease", "metadata": {"name": "keystone-operator", "namespace": "test"},
            "spec": {"chart": {"spec": {
                "chart": "./operators/keystone/helm/keystone-operator", "reconcileStrategy": "Revision",
                "sourceRef": {"kind": "GitRepository", "name": "c5c3-operator-charts", "namespace": "flux-system"},
            }}},
        }))
        self.lock = self.cwd / "components.lock.json"
        self.registry = {}
        for name, p in (self.pins["components"] | self.pins["upstream"]).items():
            for kind, art in p.items():
                if kind == "version":
                    continue
                repo, version = art["repository"], p["version"]
                signer = "https://github.com/C5C3/c5c3/.github/workflows/component-release.yaml@refs/heads/release/0.9"
                if name == "openbao-operator":
                    workflow = "release" if kind == "chart" else "reusable-build"
                    signer = f"https://github.com/kubebao/openbao-operator/.github/workflows/{workflow}.yml@refs/tags/{version}"
                self.register(repo, version, art["digest"], art["revision"], signer)
        config = self.openbao_record("chart")["config"]
        bao = upstream["openbao-operator"]
        self.images = [{"name": p["repository"].split("/")[-1], "image": p["repository"] + ":" + bao["version"]}
                       for k, p in bao.items() if k not in ("chart", "version")]
        self.metadata = self.registry[upstream_chart["repository"] + "@" + config]
        self.metadata["annotations"] = {"artifacthub.io/images": json.dumps(self.images)}
        write("hack/ci-render-distribution.py",
              "import sys, pathlib\npathlib.Path('rendered').write_bytes(sys.stdin.buffer.read())")
        self.save_registry()
        (self.cwd / "bin").mkdir()
        for tool in ("crane", "cosign", "openssl", "gh", "git", "syft"):
            script = self.cwd / "bin" / tool
            script.write_text(REGISTRY)
            script.chmod(0o755)
        self.plan = self.cwd / "release-plan.json"
        self.release = {"gitHead": COMMIT, "gitTag": "v" + RC, "notes": "candidate notes"}
        self.plan.write_text(json.dumps({"nextRelease": self.release, "components": components}))
        self.env = dict(os.environ, PATH=str(self.cwd / "bin") + os.pathsep + os.environ["PATH"],
                        GITHUB_SHA=COMMIT, RC_SOURCE=COMMIT, GITHUB_ENV=str(self.cwd / "env"))

    def register(self, repo, version, digest, revision, signer):
        config = shasum((repo + version).encode())
        record = {"digest": digest, "revision": revision, "config": config, "signer": signer}
        if "/charts/" not in repo:
            record["manifests"] = [{"platform": {"os": "linux", "architecture": arch},
                                    "digest": shasum((digest + arch).encode())}
                                   for arch in ("arm64", "amd64")]
        self.registry[repo + ":" + version] = self.registry[repo + "@" + digest] = record
        self.registry[repo + "@" + config] = {"name": repo.split("/")[-1], "version": version}

    def save_registry(self):
        (self.cwd / "registry.json").write_text(json.dumps(self.registry))

    def publish(self, files):
        assets = [{"name": name, "digest": shasum(data)} for name, data in files.items()]
        (self.cwd / "release.json").write_text(json.dumps({"isDraft": False, "isPrerelease": True, "assets": assets}))

    def cli(self, *args, ok=True, **env):
        result = subprocess.run([sys.executable, SCRIPT, *args], cwd=self.cwd, capture_output=True,
                                env=dict(self.env, EXPECTED_VERSION="0.9.0" if args[0] == "stable" else RC, **env))
        self.assertEqual(result.returncode == 0, ok, result.stderr.decode())
        return result.stderr.decode()

    def openbao_record(self, kind):
        pin = self.pins["upstream"]["openbao-operator"]
        return self.registry[pin[kind]["repository"] + ":" + pin["version"]]

    def test_upstream_check_uses_candidate_values_without_a_plan(self):
        self.plan.unlink()
        self.cli("capture-upstream", "--check-only")
        items = json.loads((self.cwd / "rendered").read_bytes())["items"]
        release, = [i for i in items if i["kind"] == "HelmRelease"]
        values = release["spec"]["values"]
        pin = self.pins["upstream"]["openbao-operator"]
        self.assertEqual(values["image"]["digest"], pin["image"]["digest"])
        self.assertEqual(values["helperImages"], {k: pin[k]["repository"] + "@" + pin[k]["digest"]
                                                  for k in ("init", "backup", "upgrade")})
        self.assertFalse(self.plan.exists())

    def test_failed_render_leaves_candidate_plan_untouched(self):
        before = self.plan.read_bytes()
        (self.cwd / "hack/ci-render-distribution.py").write_text("raise SystemExit(1)")
        self.cli("capture-upstream", ok=False)
        self.assertEqual(self.plan.read_bytes(), before)

    def test_unreviewed_chart_images_stop_capture(self):
        for entries in (self.images[1:], self.images + self.images[:1],
                        [dict(self.images[0], image="other/operator:1"), *self.images[1:]]):
            self.metadata["annotations"]["artifacthub.io/images"] = json.dumps(entries)
            self.save_registry()
            self.cli("capture-upstream", ok=False)
            self.assertNotIn("upstream", json.loads(self.plan.read_bytes()))

    def test_openbao_signature_order(self):
        # OpenBao 0.7.0 has no revision annotations. Its images share
        # digests with PR builds, each with their own signing certificate.
        records = [self.openbao_record(kind) for kind in ("chart", "image", "init", "backup", "upgrade")]
        for record in records:
            release = (record["signer"], record.pop("revision"))
            pr = (record["signer"].split("@")[0] + "@refs/pull/981/merge", "c" * 40)
            record["signatures"] = [pr, release]
        for pr_first in (True, False):
            with self.subTest(pr_first=pr_first):
                self.save_registry()
                self.cli("capture-upstream")
                self.assertEqual(json.loads(self.plan.read_bytes())["upstream"], self.pins["upstream"])
            for record in records:
                record["signatures"].reverse()

    def test_openbao_rejects_conflicting_chart_revisions(self):
        chart = self.openbao_record("chart")
        chart["signatures"] = [(chart["signer"], chart.pop("revision")), (chart["signer"], "c" * 40)]
        self.save_registry()
        self.cli("capture-upstream", ok=False)

    def test_openbao_requires_image_signature_from_chart_release(self):
        image = self.openbao_record("image")
        signer = image["signer"]
        revision = image.pop("revision")
        for signature in ((signer.split("@")[0] + "@refs/pull/981/merge", revision), (signer, "c" * 40)):
            with self.subTest(signature=signature):
                image["signatures"] = [signature]
                self.save_registry()
                self.cli("capture-upstream", ok=False)
                self.assertNotIn("upstream", json.loads(self.plan.read_bytes()))

    def test_openbao_rejects_signed_image_pin_from_another_commit(self):
        self.cli("capture-upstream")
        plan = json.loads(self.plan.read_bytes())
        plan["upstream"]["openbao-operator"]["init"]["revision"] = "c" * 40
        self.plan.write_text(json.dumps(plan))
        self.openbao_record("init")["revision"] = "c" * 40
        self.save_registry()
        self.cli("candidate", ok=False)

    def assert_image_sboms(self, original, manifest):
        self.assertEqual(original.keys(), {"components.lock.json", "release-manifest.json", "install.yaml",
                                           "COMPONENTS.md", "RELEASE_NOTES.md", "SHA256SUMS", ARCHIVE, SIGNATURE})
        self.assertEqual(manifest["sbomArchive"], ARCHIVE)
        self.assertEqual(manifest["sbomSignature"], SIGNATURE)
        self.assertEqual(original["SHA256SUMS"], checksums(original))
        with tarfile.open(fileobj=io.BytesIO(original[ARCHIVE]), mode="r:gz") as archive:
            self.assertEqual(archive.getnames(), sorted(manifest["sboms"]))
            self.assertTrue(all(m.isfile() and m.mtime == 0 for m in archive))
            documents = {m.name: json.load(archive.extractfile(m)) for m in archive}
        sboms = {}
        for ref, record in self.registry.items():
            if "@" not in ref:
                continue
            for child in record.get("manifests", []):
                repo = ref.split("@")[0]
                arch = child["platform"]["architecture"]
                filename = f"sboms/sbom-{repo.split('/')[-1]}-linux-{arch}.cyclonedx.json"
                subject = repo + "@" + child["digest"]
                sboms[filename] = {"image": ref, "subject": subject, "platform": "linux/" + arch}
                bom = documents[filename]
                component = bom["metadata"]["component"]
                self.assertEqual(component["name"] + "@" + component["version"], subject)
                self.assertEqual(bom["components"][0]["name"], "package-linux/" + arch)
        self.assertEqual(len(sboms), 12)  # Two operators and four OpenBao images on two platforms.
        self.assertEqual(manifest["sboms"], sboms)

    def test_candidate_retry_frozen_pins_and_promotion(self):
        self.cli("capture-upstream")
        self.assertEqual(json.loads(self.plan.read_bytes())["upstream"], self.pins["upstream"])
        self.cli("candidate")
        directory = self.cwd / "assets"
        original = {p.name: p.read_bytes() for p in directory.iterdir()}
        self.assertEqual(json.loads(original["components.lock.json"]), self.pins)
        manifest = json.loads(original["release-manifest.json"])
        self.assertEqual(manifest["candidate"], "v" + RC)
        self.assert_image_sboms(original, manifest)
        # The bundle pins the Git-sourced release to its signed chart, whatever source deploy/ names.
        items = json.loads(original["install.yaml"])["items"]
        keystone = next(i for i in items if i["kind"] == "HelmRelease" and i["metadata"]["name"] == "keystone-operator")
        self.assertEqual(keystone["spec"]["chartRef"],
                         {"kind": "OCIRepository", "name": "keystone-operator", "namespace": "flux-system"})
        self.assertNotIn("chart", keystone["spec"])
        self.assertEqual([i for i in items if i["kind"] == "GitRepository"], [])
        # A clean retry restores the signed archive and bundle without rescanning.
        for path in directory.iterdir():
            if path.name not in (ARCHIVE, SIGNATURE):
                path.unlink()
        self.env.update(SIGN_FAIL="1", SYFT_FAIL="1")
        self.cli("candidate")
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        directory.rename(self.cwd / "published")
        self.publish(original)
        # A later commit landed on the release branch after this RC passed testing.
        self.env.update(GITHUB_SHA="d" * 40, CHECKOUT_SHA=COMMIT, COMPONENT_SOURCE=COMMIT)
        promotion = {"nextRelease": {"gitTag": "v0.9.0", "gitHead": COMMIT}}
        self.plan.write_text(json.dumps({**promotion, "candidateTag": "v0.9.0-rc.1"}))
        self.cli("stable", ok=False)
        self.plan.write_text(json.dumps({**promotion, "candidateTag": "v" + RC}))
        self.cli("stable")
        self.assertEqual((self.cwd / "blob.log").read_text().splitlines(),
                         ["sign-blob", "verify-blob", "verify-blob", "verify-blob"])
        self.assertEqual(original, {p.name: p.read_bytes() for p in directory.iterdir()})
        self.assertEqual((self.cwd / "env").read_text(), "CANDIDATE_TAG=v" + RC + "\n")
        self.cli("stable", ok=False, RC_SOURCE="c" * 40)
        (self.cwd / "published/install.yaml").write_text("modified")
        self.cli("stable", ok=False)

    def test_candidate_requires_both_platforms_valid_scans_and_verified_signature(self):
        self.cli("capture-upstream")
        for failure in ("SYFT_FAIL", "SYFT_WRONG_IMAGE", "SIGN_FAIL", "VERIFY_FAIL"):
            with self.subTest(failure=failure):
                self.cli("candidate", ok=False, **{failure: "1"})
                self.assertFalse((self.cwd / "assets").exists())
        self.openbao_record("backup")["manifests"].pop()
        self.save_registry()
        self.cli("candidate", ok=False)
        self.assertFalse((self.cwd / "assets").exists())

    def test_candidate_rechecks_restored_sboms(self):
        self.cli("capture-upstream")
        self.cli("candidate")
        saved = self.cwd / "assets" / SIGNATURE
        saved.write_text(json.dumps({**json.loads(saved.read_bytes()), "sha": "c" * 40}))
        self.assertIn("untrusted SBOM signature", self.cli("candidate", ok=False))
        saved.unlink()
        self.assertIn("Incomplete signed SBOM artifact", self.cli("candidate", ok=False))

    def test_stable_rejects_invalid_signatures_and_members_even_with_fresh_checksums(self):
        self.cli("capture-upstream")
        self.cli("candidate")
        published = (self.cwd / "assets").rename(self.cwd / "published")
        self.plan.write_text(json.dumps({"candidateTag": "v" + RC,
                                        "nextRelease": {"gitTag": "v0.9.0", "gitHead": COMMIT}}))

        def promote():
            assets = {p.name: p.read_bytes() for p in published.iterdir()}
            assets["SHA256SUMS"] = checksums(assets)
            (published / "SHA256SUMS").write_bytes(assets["SHA256SUMS"])
            self.publish(assets)
            return self.cli("stable", ok=False)

        bundle = published / ARCHIVE
        signature = published / SIGNATURE
        signed = json.loads(signature.read_bytes())
        signature.unlink()
        self.assertIn("Unexpected candidate asset set", promote())
        for field, value in (("issuer", "https://untrusted.example"),
                             ("identity", signed["identity"].replace("release/0.9", "release/0.8")),
                             ("identity", signed["identity"].replace("ci.yaml", "component-release.yaml")),
                             ("sha", "c" * 40)):
            with self.subTest(field=field, value=value):
                signature.write_text(json.dumps({**signed, field: value}))
                self.assertIn("untrusted SBOM signature", promote())
        signature.write_text(json.dumps(signed))
        path = published / "release-manifest.json"
        manifest = json.loads(path.read_bytes())
        for change in ({"sboms": {}}, {"installation": "wrong.yaml"}):
            path.write_text(json.dumps({**manifest, **change}))
            self.assertIn("Candidate manifest differs", promote())
        path.write_text(json.dumps(manifest))
        with tarfile.open(bundle, "r:gz") as archive:
            files = {m.name: archive.extractfile(m).read() for m in archive}
        bundle.write_bytes(b"tampered")
        self.assertIn("untrusted SBOM signature", promote())

        def repack(entries):
            with tarfile.open(bundle, "w:gz") as archive:
                for name, data in entries:
                    member = tarfile.TarInfo(name)
                    member.size = len(data)
                    archive.addfile(member, io.BytesIO(data))
            # Exercise the member checks independently of signature verification.
            signature.write_text(json.dumps({**signed, "digest": shasum(bundle.read_bytes())}))

        amd = "sboms/sbom-openbao-init-linux-amd64.cyclonedx.json"
        arm = "sboms/sbom-openbao-init-linux-arm64.cyclonedx.json"
        bundle.unlink()
        self.assertIn("Unexpected candidate asset set", promote())
        repack([(name, data) for name, data in files.items() if name != amd])
        self.assertIn("Missing SBOM archive members", promote())
        repack([*files.items(), (amd, files[amd])])
        self.assertIn("Unexpected or duplicate SBOM archive member", promote())
        files[amd] = files[arm]
        repack(files.items())
        self.assertIn("Expected a CycloneDX image SBOM", promote())
        self.assertFalse((self.cwd / "assets").exists())

    def test_select_new_signed_version_from_plan(self):
        name = "keystone-operator"
        pin = self.pins["components"][name]
        signer = "https://github.com/C5C3/c5c3/.github/workflows/component-release.yaml@refs/heads/release/0.9"
        for kind in ("chart", "image"):
            artifact = pin[kind]
            artifact.update(digest=shasum(kind.encode()), revision=COMMIT)
            self.register(artifact["repository"], "8.1.2", artifact["digest"], COMMIT, signer)
        pin["version"] = "8.1.2"
        self.plan.write_text(json.dumps({"nextRelease": self.release, "components": self.pins["components"]}))
        self.save_registry()
        self.cli("capture-upstream")
        self.env["COMPONENT_SOURCE"] = "d" * 40
        self.cli("candidate", ok=False)
        del self.env["COMPONENT_SOURCE"]
        self.cli("candidate")
        self.assertEqual(json.loads((self.cwd / "assets/components.lock.json").read_bytes()), self.pins)

        chart = pin["chart"]
        record = self.registry[chart["repository"] + ":" + pin["version"]]
        record["signer"] = signer + "-unrelated"
        self.save_registry()
        self.cli("candidate", ok=False)

    def test_verify_serializes_cosign_and_checks_every_digest(self):
        log = self.cwd / "verified.log"
        log.touch()
        self.lock.write_text(json.dumps(self.pins))
        self.cli("verify")
        expected = [ref for ref, record in self.registry.items() if "@" in ref and "signer" in record]
        self.assertCountEqual(log.read_text().splitlines(), expected)

    def test_registry_drift_and_untrusted_signer(self):
        self.cli("capture-upstream")
        pin = self.pins["components"]["barbican-operator"]
        chart = pin["chart"]
        record = self.registry[chart["repository"] + ":" + pin["version"]]
        record["digest"] = shasum(b"different")
        self.save_registry()
        self.cli("candidate", ok=False)
        record.update(digest=chart["digest"], revision="0" * 40)
        self.save_registry()
        self.cli("candidate", ok=False)
        record.update(revision=chart["revision"], signer="https://github.com/untrusted")
        self.save_registry()
        self.cli("candidate", ok=False)
        self.assertFalse((self.cwd / "assets").exists())

    def test_stale_plan_or_incomplete_inventory(self):
        self.cli("capture-upstream")
        plan = json.loads(self.plan.read_bytes())
        lock = dict(self.pins)
        del lock["components"]["keystone-operator"]
        self.lock.write_text(json.dumps(lock))
        self.cli("verify", ok=False)
        self.plan.write_text(json.dumps({**plan, "components": lock["components"]}))
        self.cli("candidate", ok=False)
        self.plan.write_text(json.dumps(plan))
        self.env["GITHUB_SHA"] = "d" * 40
        self.cli("candidate", ok=False)
        self.assertFalse((self.cwd / "assets").exists())


if __name__ == "__main__":
    unittest.main()
