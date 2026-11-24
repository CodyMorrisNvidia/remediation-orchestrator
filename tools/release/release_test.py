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
        signatures = patch.object(release, "verify_release_commits")
        signatures.start()
        self.addCleanup(signatures.stop)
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

    def test_every_release_branch_commit_requires_verified_signature(self):
        release.git("tag", self.tag)
        Path("README.md").write_text("stabilized")
        release.git("commit", "-qam", "fix: stabilize")
        tip = release.git("rev-parse", "HEAD")
        api = LocalGitHub()

        def verification(method, path):
            return {"commit": {"verification": {"verified": not path.endswith(self.sha), "reason": "unsigned"}}}

        with patch.object(api, "request", side_effect=verification):
            with self.assertRaisesRegex(ValueError, self.sha):
                release.verify_release_commits(api, self.tag, tip)
        with patch.object(
            api, "request", return_value={"commit": {"verification": {"verified": True, "reason": "valid"}}}
        ) as calls:
            release.verify_release_commits(api, self.tag, tip)
        self.assertEqual({call.args[1] for call in calls.call_args_list}, {f"/commits/{self.sha}", f"/commits/{tip}"})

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

    def test_draft_stays_unpublished_on_download_verification_failure_and_retry(self):
        api = LocalGitHub()
        api.request = unittest.mock.Mock(return_value={"draft": True, "id": 42})
        with (
            patch.object(release, "promote"),
            patch.object(release.subprocess, "run"),
            patch.object(release, "verify_assets", side_effect=ValueError("invalid signature")),
        ):
            with self.assertRaisesRegex(ValueError, "invalid signature"):
                release.publish(api, self.tag, self.sha)
        self.assertEqual(api.request.call_count, 1)
        with (
            patch.object(release, "promote"),
            patch.object(release.subprocess, "run"),
            patch.object(release, "verify_assets") as verify,
        ):
            release.publish(api, self.tag, self.sha)
        self.assertEqual(verify.call_args.args[:2], (self.sha, self.tag))
        self.assertEqual(
            api.request.call_args.args, ("PATCH", "/releases/42", {"draft": False, "make_latest": "legacy"})
        )


if __name__ == "__main__":
    unittest.main()
