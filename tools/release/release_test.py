#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise release-note selection and publication retries against real Git trees."""

import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).absolute().parents[2]
SPEC = importlib.util.spec_from_file_location("release", ROOT / ".github/scripts/release.py")
release = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(release)


class LocalGitHub(release.GitHub):
    """Replace GitHub I/O with local refs; every mutation is recorded."""

    def __init__(self):
        self.repo = "example/remediation-orchestrator"
        self.releases = []
        self.requests = []

    def ref(self, name):
        result = subprocess.run(
            ["git", "rev-parse", "--verify", f"refs/{name}^{{commit}}"], text=True, capture_output=True
        )
        return result.stdout.strip() if result.returncode == 0 else None

    def pages(self, path):
        assert path == "/releases"
        return iter(self.releases)

    def request(self, method, path, payload=None, missing_ok=False):
        if method == "GET" and path.startswith("/commits/"):
            return {"commit": {"verification": {"verified": True, "reason": "valid"}}}
        self.requests.append((method, path, payload))
        if (method, path) == ("POST", "/git/refs"):
            release.git("update-ref", payload["ref"], payload["sha"], "0" * 40)
            return None
        if method == "POST" and path.startswith("/actions/workflows/") and path.endswith("/dispatches"):
            return None
        raise AssertionError(f"Unexpected request: {method} {path}")


class ReleaseNotesTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        cwd = Path.cwd()
        os.chdir(directory.name)
        self.addCleanup(os.chdir, cwd)
        release.git("init", "-q", "-b", "main")
        release.git("config", "user.name", "Example Maintainer")
        release.git("config", "user.email", "maintainer@example.com")
        release.git("config", "commit.gpgsign", "false")
        self.api = LocalGitHub()
        tags = patch.object(release, "signed_tag", side_effect=lambda api, tag, sha: api.ensure_ref("tags/" + tag, sha))
        tags.start()
        self.addCleanup(tags.stop)
        self.env = patch.dict(os.environ, {"GITHUB_SERVER_URL": "https://github.com", "GITHUB_RUN_ID": "123"})
        self.env.start()
        self.addCleanup(self.env.stop)

    def commit(self, files):
        for name, content in files.items():
            path = Path(name)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)
        release.git("add", ".")
        release.git("commit", "-q", "-m", "test: prepare example candidate")
        return release.git("rev-parse", "HEAD")

    def candidate(self, version="1.2.0", notes="## Changes\n\nReviewed example notes."):
        files = {"README.md": "Example source\n", "MODULES.md": "# Module catalog\n"}
        if notes is not None:
            files[f"release-notes/v{version}.md"] = notes
        sha = self.commit(files)
        release.git("branch", f"release/{version}")
        tag = f"v{version}-rc.1"
        release.git("tag", tag)
        return tag, sha

    def body(self, tag, sha):
        result = release.release_notes(self.api, tag, sha, "body.md")
        return Path(result["body_path"]).read_text()

    def test_selected_version_and_approved_revision_ignore_newer_notes(self):
        tag, approved = self.candidate()
        self.commit({"release-notes/v1.2.0.md": "NEWER NOTES", "release-notes/v1.3.0.md": "OTHER VERSION"})
        release.git("branch", "-f", "release/1.2.0", "HEAD")
        release.git("tag", "v1.2.0-rc.2")
        Path("release-notes/v1.2.0.md").write_text("UNCOMMITTED NOTES")
        body = self.body(tag, approved)
        self.assertIn("Reviewed example notes.", body)
        self.assertNotIn("NEWER", body)
        self.assertNotIn("UNCOMMITTED", body)
        self.assertNotIn("OTHER VERSION", body)
        self.assertIn(f"`{approved}`", body)
        self.assertIn(f"/blob/{approved}/MODULES.md", body)
        self.assertIn("Modules inherit Experimental unless they declare a lifecycle override.", body)
        self.assertEqual(self.api.requests, [])
        self.assertNotIn("first public release", body)

    def test_release_specific_context_comes_from_reviewed_notes(self):
        notes = "This is the first public release; numbering continues the earlier private release sequence."
        tag, sha = self.candidate("0.12.0", notes)
        body = self.body(tag, sha)
        self.assertEqual(body.count(notes), 1)
        self.assertIn("Experimental and intended for evaluation", body)
        self.assertEqual(body.count("### Project lifecycle"), 1)
        self.assertEqual(body.count("### Promotion"), 1)
        self.assertEqual(self.api.requests, [])

    def test_missing_notes_fail_before_stable_tag(self):
        tag, sha = self.candidate(notes=None)
        for operation in (
            lambda: release.select_candidate(self.api, tag),
            lambda: self.body(tag, sha),
            lambda: release.promote(self.api, tag, sha),
        ):
            with self.assertRaisesRegex(ValueError, "required in the approved candidate"):
                operation()
        self.assertIsNone(self.api.ref("tags/v1.2.0"))
        self.assertFalse(Path("body.md").exists())
        self.assertEqual(self.api.requests, [])

    def test_early_candidate_without_notes_still_starts_checks(self):
        tag, sha = self.candidate(notes=None)
        self.assertEqual(release.check_candidate(self.api, tag)["sha"], sha)
        self.assertEqual(len(self.api.requests), 7)
        for method, path, payload in self.api.requests:
            self.assertEqual(method, "POST")
            self.assertTrue(path.endswith("/dispatches"))
            self.assertEqual(payload, {"ref": tag})
        self.assertIsNone(self.api.ref("tags/v1.2.0"))

    def test_candidate_checks_reject_invalid_notes_before_dispatch(self):
        tag, _ = self.candidate(notes=" \n\t")
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            release.check_candidate(self.api, tag)
        self.assertEqual(self.api.requests, [])
        self.assertIsNone(self.api.ref("tags/v1.2.0"))

    def test_notes_added_during_stabilization_require_the_new_candidate(self):
        tag, sha = self.candidate(notes=None)
        approved = self.commit({"release-notes/v1.2.0.md": "Reviewed during stabilization."})
        release.git("branch", "-f", "release/1.2.0", approved)
        release.git("tag", "v1.2.0-rc.2", approved)
        with self.assertRaisesRegex(ValueError, "required in the approved candidate"):
            self.body(tag, sha)
        self.assertIn("Reviewed during stabilization.", self.body("v1.2.0-rc.2", approved))
        release.check_candidate(self.api, "v1.2.0-rc.2")
        release.promote(self.api, "v1.2.0-rc.2", approved)
        self.assertEqual(self.api.ref("tags/v1.2.0"), approved)

    def test_empty_notes_fail_promotion(self):
        tag, sha = self.candidate(notes=" \n\t")
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            release.promote(self.api, tag, sha)
        self.assertEqual(self.api.requests, [])

    def test_note_whitespace_is_preserved_in_loader_and_body(self):
        release.git("config", "core.autocrlf", "false")
        notes = "    example --command\r\n\r\nReviewed text with a hard break.  \r\n \t\r\n"
        tag, sha = self.candidate(notes=notes)
        self.assertEqual(release.custom_notes("1.2.0", sha), notes)
        result = release.release_notes(self.api, tag, sha, "body.md")
        body = Path(result["body_path"]).read_bytes()
        self.assertTrue(body.endswith(b"\n\n" + notes.encode("utf-8") + b"\n"))

    def test_unreadable_revision_fails(self):
        self.candidate(notes=None)
        with self.assertRaises(subprocess.CalledProcessError):
            release.custom_notes("1.2.0", "f" * 40)

    def test_symlink_is_rejected(self):
        self.commit({"README.md": "Example source"})
        Path("release-notes").mkdir()
        Path("release-notes/v1.2.0.md").symlink_to("../README.md")
        sha = self.commit({"marker": "Example"})
        with self.assertRaisesRegex(ValueError, "regular Markdown file"):
            release.custom_notes("1.2.0", sha)

    def test_markdown_examples_pass_through_with_promotion_provenance(self):
        notes = (
            "## Changes\n\nMarkdown examples:\n\n"
            "```markdown\n### Promotion\n```\n\n"
            "~~~markdown\nProject lifecycle\n-----------------\n~~~\n\n"
            "Upgrade notes\n-------------\n\nReviewed instructions."
        )
        tag, sha = self.candidate(notes=notes)
        self.assertEqual(release.custom_notes("1.2.0", sha), notes)
        body = self.body(tag, sha)
        self.assertIn(f"### Promotion\n\n- Approved release candidate: `{tag}`", body)
        self.assertIn(f"- Approved source revision: `{sha}`", body)
        self.assertIn(f"- Promotion run: https://github.com/{self.api.repo}/actions/runs/123", body)
        self.assertTrue(body.endswith(f"\n\n{notes}\n"))

    def test_unclosed_fence_cannot_hide_generated_provenance(self):
        tag, sha = self.candidate(notes="## Changes\n\n```markdown\nExample with an unclosed fence.")
        body = self.body(tag, sha)
        fence = body.index("```markdown")
        self.assertLess(body.index("### Project lifecycle"), fence)
        self.assertLess(body.index("### Promotion"), fence)
        self.assertLess(body.index(f"`{sha}`"), fence)
        self.assertLess(body.index(f"https://github.com/{self.api.repo}/actions/runs/123"), fence)

    def test_oversized_body_fails_before_tag_including_utf16_characters(self):
        tag, sha = self.candidate(notes="Example " + "\U0001f600" * 63000)
        with self.assertRaisesRegex(ValueError, "124999-character limit"):
            self.body(tag, sha)
        self.assertIsNone(self.api.ref("tags/v1.2.0"))
        self.assertFalse(Path("body.md").exists())
        self.assertEqual(self.api.requests, [])

    def test_moved_candidate_rejects_old_approval_before_publication(self):
        tag, approved = self.candidate()
        newer = self.commit({"README.md": "Updated example source"})
        release.git("branch", "-f", "release/1.2.0", newer)
        release.git("tag", "-f", tag, newer)
        with self.assertRaisesRegex(ValueError, "changed after"):
            self.body(tag, approved)
        with self.assertRaisesRegex(ValueError, "changed after"):
            release.promote(self.api, tag, approved)
        self.assertIsNone(self.api.ref("tags/v1.2.0"))
        self.assertEqual(self.api.requests, [])

    def test_retry_reuses_stable_tag_and_replaces_body_without_duplicates(self):
        tag, sha = self.candidate()
        original = self.body(tag, sha)
        release.promote(self.api, tag, sha)
        self.api.releases.append({"tag_name": "v1.2.0", "draft": True, "prerelease": False})
        Path("body.md").write_text("Partial draft body")
        retry = self.body(tag, sha)
        release.promote(self.api, tag, sha)
        self.assertEqual(retry, original)
        self.assertEqual(self.api.ref("tags/v1.2.0"), sha)
        self.assertEqual(len(self.api.requests), 1)
        self.api.releases[0]["draft"] = False
        with self.assertRaisesRegex(ValueError, "already been published"):
            release.promote(self.api, tag, sha)
        self.assertEqual(len(self.api.requests), 1)

    def test_conflicting_stable_tag_remains_immutable(self):
        tag, approved = self.candidate()
        other = self.commit({"README.md": "Another example revision"})
        release.git("tag", "v1.2.0", other)
        with self.assertRaisesRegex(ValueError, "different commit"):
            release.promote(self.api, tag, approved)
        self.assertEqual(self.api.ref("tags/v1.2.0"), other)

    def test_old_tag_retry_links_to_trusted_catalog_without_changing_reviewed_notes(self):
        tag, _ = self.candidate()
        release.git("rm", "MODULES.md")
        approved = self.commit({"README.md": "Older source without a catalog"})
        release.git("branch", "-f", "release/1.2.0", approved)
        release.git("tag", "-f", tag, approved)
        with self.assertRaisesRegex(ValueError, "regular MODULES.md"):
            self.body(tag, approved)
        self.assertFalse(Path("body.md").exists())
        release.git("tag", "v1.2.0", approved)
        helper = self.commit({"MODULES.md": "# Current catalog", "release-notes/v1.2.0.md": "NEWER NOTES"})
        body = self.body(tag, approved)
        self.assertIn(f"/blob/{helper}/MODULES.md", body)
        self.assertIn("Reviewed example notes.", body)
        self.assertNotIn("NEWER NOTES", body)
        self.assertEqual(self.api.requests, [])

    def test_workflow_prepares_notes_and_sbom_before_tag_and_upload(self):
        workflow = (ROOT / ".github/workflows/release.yml").read_text()
        positions = [
            workflow.index(text)
            for text in (
                "release.py notes",
                "release.py sbom",
                "release.py assets",
                "cosign sign-blob",
                "release.py verify",
                "release.py promote",
                "uses: softprops/action-gh-release@",
                "release.py publish",
            )
        ]
        self.assertEqual(positions, sorted(positions))
        self.assertIn("body_path: ${{ steps.notes.outputs.body_path }}", workflow)
        self.assertIn("append_body: false", workflow)
        self.assertIn("generate_release_notes: false", workflow)
        self.assertIn("files: ${{ runner.temp }}/release-assets/*", workflow)
        self.assertNotIn("runner.temp", workflow.split("\n  promote:\n")[1].split("    steps:")[0])
        self.assertIn("RELEASE_ID: ${{ steps.draft.outputs.id }}", workflow)
        self.assertIn("draft: true", workflow)
        self.assertIn("github.ref == 'refs/heads/main'", workflow)
        self.assertIn("id-token: write", workflow)
        self.assertIn("fail_on_unmatched_files: true", workflow)


class SigningTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        cwd = Path.cwd()
        os.chdir(directory.name)
        self.addCleanup(os.chdir, cwd)
        release.git("init", "-q", "-b", "main")
        release.git("config", "user.name", "Example")
        release.git("config", "user.email", "example@example.com")
        release.git("config", "commit.gpgsign", "false")
        Path("README.md").write_text("Approved source")
        release.git("add", ".")
        release.git("commit", "-qm", "test: candidate")
        self.sha = release.git("rev-parse", "HEAD")
        self.tag = "v1.2.0-rc.1"
        self.env = patch.dict(
            os.environ,
            {
                "GITHUB_REPOSITORY": "dsx-ai-factory/remediation-orchestrator",
                "GITHUB_RUN_ID": "123",
                "GITHUB_RUN_ATTEMPT": "1",
                "RELEASE_TAG_SIGNER_EMAIL": "signer@example.com",
                "GITHUB_SHA": self.sha,
            },
        )
        self.env.start()
        self.addCleanup(self.env.stop)

    def assets(self):
        root = Path("assets")
        root.mkdir()
        sbom = {
            "bomFormat": "CycloneDX",
            "components": [{"name": "example"}],
            "metadata": {
                "component": {"version": "1.2.0", "properties": [{"name": "nro:source:revision", "value": self.sha}]}
            },
        }
        (root / release.FILES[1]).write_text(json.dumps(sbom))
        release.source_assets(self.sha, self.tag, root)
        for name in release.FILES:
            (root / (name + ".sigstore.json")).write_text("test bundle")
        return root

    def test_archive_uses_approved_tree_and_provenance_binds_all_payloads(self):
        Path("README.md").write_text("Unapproved working tree")
        root = self.assets()
        archive = subprocess.run(
            ["tar", "-xOzf", str(root / release.FILES[0]), "remediation-orchestrator-1.2.0/README.md"],
            check=True,
            capture_output=True,
        )
        self.assertEqual(archive.stdout, b"Approved source")
        with patch.object(release.subprocess, "run") as verify:
            release.verify_assets(self.sha, self.tag, root)
        self.assertEqual(verify.call_count, 4)
        for call in verify.call_args_list:
            self.assertIn(release.IDENTITY, call.args[0])
            self.assertIn(release.ISSUER, call.args[0])

    def test_signature_failure_is_fatal(self):
        root = self.assets()
        with patch.object(release.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "cosign")):
            with self.assertRaises(subprocess.CalledProcessError):
                release.verify_assets(self.sha, self.tag, root)

    def test_wrong_candidate_and_tampering_fail_even_with_valid_signatures(self):
        root = self.assets()
        with patch.object(release.subprocess, "run"):
            with self.assertRaisesRegex(ValueError, "provenance"):
                release.verify_assets("a" * 40, self.tag, root)
            with self.assertRaisesRegex(ValueError, "provenance"):
                release.verify_assets(self.sha, "v1.2.0-rc.2", root)
            (root / release.FILES[0]).write_bytes(b"tampered")
            with self.assertRaisesRegex(ValueError, "provenance"):
                release.verify_assets(self.sha, self.tag, root)

    def test_signed_but_inconsistent_checksums_are_rejected(self):
        root = self.assets()
        (root / "SHA256SUMS").write_text("incorrect checksum manifest\n")
        statement = json.loads((root / "provenance.json").read_text())
        statement["subject"][2]["digest"]["sha256"] = release.digest(root / "SHA256SUMS")
        (root / "provenance.json").write_text(json.dumps(statement))
        with patch.object(release.subprocess, "run"):
            with self.assertRaisesRegex(ValueError, "checksum mismatch"):
                release.verify_assets(self.sha, self.tag, root)

    def test_missing_bundle_and_stale_retry_asset_are_rejected(self):
        root = self.assets()
        extra = root / "old-unsigned.zip"
        extra.touch()
        with self.assertRaisesRegex(ValueError, "asset set"):
            release.verify_assets(self.sha, self.tag, root)
        extra.unlink()
        (root / "SHA256SUMS.sigstore.json").unlink()
        with self.assertRaisesRegex(ValueError, "asset set"):
            release.verify_assets(self.sha, self.tag, root)

    def test_sbom_scanner_receives_approved_tree_instead_of_working_tree(self):
        Path("README.md").write_text("Unapproved working tree")
        real_run = subprocess.run
        scanner = str(Path("trivy").resolve())

        def scan(args, **kwargs):
            if args[0] != scanner:
                return real_run(args, **kwargs)
            source = Path(kwargs["cwd"]) / args[-1]
            self.assertEqual((source / "README.md").read_text(), "Approved source")
            config = Path(args[args.index("--config") + 1])
            self.assertEqual(config, Path(release.__file__).resolve().parents[2] / "tools/license_check/trivy.yaml")
            raw = Path(args[args.index("--output") + 1])
            raw.write_text(
                json.dumps(
                    {
                        "bomFormat": "CycloneDX",
                        "components": [{"name": "dependency"}],
                        "metadata": {"component": {"name": "scanner-root"}},
                    }
                )
            )

        with patch.object(release.subprocess, "run", side_effect=scan):
            release.source_sbom(self.sha, self.tag, scanner, "sbom.json")
        component = json.loads(Path("sbom.json").read_text())["metadata"]["component"]
        self.assertEqual(component["version"], "1.2.0")
        self.assertIn({"name": "nro:source:revision", "value": self.sha}, component["properties"])

    def test_sbom_from_another_candidate_is_rejected(self):
        root = self.assets()
        sbom = json.loads((root / release.FILES[1]).read_text())
        sbom["metadata"]["component"]["properties"][0]["value"] = "a" * 40
        (root / release.FILES[1]).write_text(json.dumps(sbom))
        with self.assertRaisesRegex(ValueError, "SBOM"):
            release.source_assets(self.sha, self.tag, root)

    def test_promotion_checks_only_the_selected_candidate_commit(self):
        release.git("tag", "v1.2.0")
        release.git("commit", "--allow-empty", "-qm", "fix: unsigned stabilization change")
        Path("release-notes").mkdir()
        for version in ("1.3.0", "1.2.1"):
            release.git("tag", f"v{version}-rc.1")
            Path(f"release-notes/v{version}.md").write_text("Release notes")
        release.git("add", "release-notes")
        release.git("commit", "-qm", "docs: reviewed notes")
        selected = release.git("rev-parse", "HEAD")
        release.git("commit", "--allow-empty", "-qm", "fix: later branch change")
        for version in ("1.3.0", "1.2.1"):
            tag = f"v{version}-rc.2"
            release.git("tag", tag, selected)
            release.git("branch", f"release/{version}", "HEAD")
            api = LocalGitHub()

            def verification(method, path):
                verified = path == f"/commits/{selected}"
                return {
                    "commit": {"verification": {"verified": verified, "reason": "valid" if verified else "unsigned"}}
                }

            with self.subTest(version=version), patch.object(api, "request", side_effect=verification) as request:
                self.assertEqual(release.select_candidate(api, tag)["sha"], selected)
                request.assert_called_once_with("GET", f"/commits/{selected}")

    def test_patch_at_previous_stable_commit_checks_selected_signature(self):
        tag = "v1.2.1-rc.1"
        Path("release-notes").mkdir()
        Path("release-notes/v1.2.1.md").write_text("Patch release notes")
        release.git("add", "release-notes")
        release.git("commit", "-qm", "docs: prepare patch notes")
        sha = release.git("rev-parse", "HEAD")
        release.git("tag", "v1.2.0", sha)
        release.git("tag", tag, sha)
        release.git("branch", "release/1.2.1", sha)
        api = LocalGitHub()
        for verified in (False, True):
            status = {"verified": verified, "reason": "valid" if verified else "unsigned"}
            with (
                self.subTest(verified=verified),
                patch.object(api, "request", return_value={"commit": {"verification": status}}) as request,
            ):
                if verified:
                    self.assertEqual(release.select_candidate(api, tag)["sha"], sha)
                else:
                    with self.assertRaisesRegex(ValueError, sha):
                        release.select_candidate(api, tag)
                request.assert_called_once_with("GET", f"/commits/{sha}")

    def test_patch_from_before_previous_stable_release_is_rejected(self):
        release.git("tag", "v1.2.1-rc.1", self.sha)
        release.git("commit", "--allow-empty", "-qm", "fix: previous stable release")
        release.git("tag", "v1.2.0")
        with self.assertRaisesRegex(ValueError, "descend from the previous stable release"):
            release.validate_patch_base(LocalGitHub(), "1.2.1")

    def test_native_ssh_tag_sign_verify_and_retry(self):
        key = Path("signing-key").resolve()
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(key)], check=True)
        os.environ["RELEASE_TAG_SSH_KEY"] = key.read_text()
        os.environ["RELEASE_TAG_ALLOWED_SIGNERS"] = "signer@example.com " + Path(str(key) + ".pub").read_text()
        self.addCleanup(os.environ.pop, "RELEASE_TAG_SSH_KEY", None)
        self.addCleanup(os.environ.pop, "RELEASE_TAG_ALLOWED_SIGNERS", None)
        api = LocalGitHub()
        real_git = release.git
        remote = {}

        def transport(*args):
            if "push" in args:
                remote["sha"] = self.sha
                return ""
            if "fetch" in args:
                return ""
            return real_git(*args)

        with (
            patch.object(api, "ref", side_effect=lambda name: remote.get("sha")),
            patch.object(release, "git", side_effect=transport),
        ):
            release.signed_tag(api, "v1.2.0", self.sha)
            original = real_git("rev-parse", "v1.2.0")
            release.signed_tag(api, "v1.2.0", self.sha)
            self.assertEqual(real_git("rev-parse", "v1.2.0"), original)
            real_git("tag", self.tag)
            allowed = Path("allowed")
            allowed.write_text(os.environ["RELEASE_TAG_ALLOWED_SIGNERS"])
            root = self.assets()
            with patch.object(release, "verify_assets", wraps=release.verify_assets) as verify:
                # Exercise real Git verification. Only the Cosign subprocess is stubbed.
                real_run = subprocess.run

                def verify_blob(args, **kwargs):
                    if args[0] == "cosign":
                        return
                    return real_run(args, **kwargs)

                with patch.object(subprocess, "run", side_effect=verify_blob):
                    release.verify_source_release("v1.2.0", root, allowed)
                    verify.assert_called_once_with(self.sha, self.tag, root)
                    real_git("update-ref", "refs/tags/v1.2.1", original)
                    with self.assertRaisesRegex(ValueError, "signed tag name"):
                        release.verify_source_release("v1.2.1", root, allowed)
                    statement = json.loads((root / "provenance.json").read_text())
                    statement["predicate"]["buildDefinition"]["externalParameters"]["candidate"] = "v1.3.0-rc.1"
                    (root / "provenance.json").write_text(json.dumps(statement))
                    with self.assertRaisesRegex(ValueError, "version and commit"):
                        release.verify_source_release("v1.2.0", root, allowed)
            os.environ["RELEASE_TAG_ALLOWED_SIGNERS"] = "other@example.com ssh-ed25519 AAAAinvalid"
            with self.assertRaises(subprocess.CalledProcessError):
                release.signed_tag(api, "v1.2.0", self.sha)

    def test_unsigned_existing_tag_is_not_replaced(self):
        release.git("tag", "v1.2.0")
        with (
            patch.dict(os.environ, {"RELEASE_TAG_ALLOWED_SIGNERS": "example"}),
            patch.object(release, "git", wraps=release.git) as commands,
        ):
            real_git = commands._mock_wraps
            commands.side_effect = lambda *args: "" if "fetch" in args else real_git(*args)
            with self.assertRaisesRegex(ValueError, "annotated and signed"):
                release.signed_tag(LocalGitHub(), "v1.2.0", self.sha)
        self.assertEqual(release.git("cat-file", "-t", "v1.2.0"), "commit")

    def test_publish_rejects_previous_attempt_files_for_same_candidate(self):
        previous = self.assets().rename("previous")
        with patch.dict(os.environ, GITHUB_RUN_ATTEMPT="2"):
            current = self.assets()
            sbom_path = current / "nro-source-sbom.cdx.json"
            sbom = json.loads(sbom_path.read_text())
            sbom["components"].append({"name": "newly detected dependency"})
            sbom_path.write_text(json.dumps(sbom))
            release.source_assets(self.sha, self.tag, current)
        bundle = "nro-source.tar.gz.sigstore.json"
        (current / bundle).write_text("new signature bundle for the same archive")
        names = sorted(p.name for p in current.iterdir())
        api = LocalGitHub()
        api.pages = unittest.mock.Mock(return_value=[{"name": name, "id": i} for i, name in enumerate(names, 1)])
        api.request = unittest.mock.Mock(return_value={"draft": True, "tag_name": "v1.2.0"})

        for stale in (set(names), {bundle}):

            def run(args, stale=stale, **kwargs):
                if args[0] == "cosign":
                    return  # Model a valid signature from either attempt.
                self.assertEqual(args[:2], ["gh", "api"])
                name = names[int(args[-1].rsplit("/", 1)[1]) - 1]
                source = previous if name in stale else current
                kwargs["stdout"].write((source / name).read_bytes())

            with (
                self.subTest(stale=stale),
                patch("sys.argv", ["release.py", "publish"]),
                patch.dict(
                    os.environ,
                    RELEASE_TAG=self.tag,
                    APPROVED_SHA=self.sha,
                    RELEASE_ID="42",
                    ASSET_DIR=str(current),
                    GITHUB_RUN_ATTEMPT="2",
                    GITHUB_OUTPUT="output",
                ),
                patch.object(release, "GitHub", return_value=api),
                patch.object(release.subprocess, "run", side_effect=run),
                patch.object(release, "validate_candidate", return_value=("1.2.0", self.sha)),
                patch.object(release, "signed_tag"),
            ):
                api.request.reset_mock()
                with self.assertRaisesRegex(ValueError, "differs from this run"):
                    release.main()
                api.request.assert_called_once_with("GET", "/releases/42")

    def test_draft_stays_unpublished_on_download_verification_failure_and_retry(self):
        api = LocalGitHub()
        root = self.assets()
        assets = [{"name": p.name, "id": n} for n, p in enumerate(sorted(root.iterdir()), 1)]
        api.request = unittest.mock.Mock(return_value={"draft": True, "id": 42, "tag_name": "v1.2.0"})
        api.pages = unittest.mock.Mock(return_value=assets)

        def download(args, stdout, check):
            asset_id = int(args[-1].rsplit("/", 1)[1])
            asset = assets[asset_id - 1]
            self.assertEqual(args[-1], f"repos/{api.repo}/releases/assets/{asset_id}")
            stdout.write((root / asset["name"]).read_bytes())

        with (
            patch.object(release, "validate_candidate", return_value=("1.2.0", self.sha)),
            patch.object(release, "signed_tag") as verify_tag,
            patch.object(release.subprocess, "run", side_effect=download),
            patch.object(release, "verify_assets", side_effect=ValueError("invalid signature")) as verify,
        ):
            with self.assertRaisesRegex(ValueError, "invalid signature"):
                release.publish(api, self.tag, self.sha, "42", root)
            api.request.assert_called_once_with("GET", "/releases/42")
            verify_tag.assert_not_called()

            def verify_download(sha, tag, directory):
                self.assertEqual((sha, tag), (self.sha, self.tag))
                for asset in assets:
                    name = asset["name"]
                    self.assertEqual((Path(directory) / name).read_bytes(), (root / name).read_bytes())

            verify.side_effect = verify_download
            api.pages.side_effect = [assets, assets[:-1]]
            with self.assertRaisesRegex(ValueError, "changed during verification"):
                release.publish(api, self.tag, self.sha, "42", root)
            self.assertNotIn("PATCH", [call.args[0] for call in api.request.call_args_list])

            api.pages.side_effect = None
            with (
                patch("sys.argv", ["release.py", "publish"]),
                patch.object(release, "GitHub", return_value=api),
                patch.dict(
                    os.environ,
                    RELEASE_TAG=self.tag,
                    APPROVED_SHA=self.sha,
                    RELEASE_ID="42",
                    ASSET_DIR=str(root),
                    GITHUB_OUTPUT="output",
                ),
            ):
                release.main()
            verify_tag.assert_called_with(api, "v1.2.0", self.sha, create=False)
        api.pages.assert_called_with("/releases/42/assets")
        api.request.assert_called_with(
            "PATCH", "/releases/42", {"tag_name": "v1.2.0", "draft": False, "make_latest": "legacy"}
        )


if __name__ == "__main__":
    unittest.main()
