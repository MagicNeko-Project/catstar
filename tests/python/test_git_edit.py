"""Unit and integration tests for git-edit."""

from __future__ import annotations

import hashlib
import io
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from scripts.git_edit import (
    GitEditError,
    HeaderEntry,
    PersonIdent,
    RawCommit,
    RawTag,
    RefUpdate,
    RewritePlan,
    main,
    parse_commit,
    parse_git_timestamp,
    parse_identity,
    parse_tag,
    parse_timezone_offset,
    serialize_commit,
    serialize_tag,
    validate_person_email,
    validate_person_name,
)

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPO_ROOT / "scripts" / "git_edit.py"


def _clean_git_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    """Build a deterministic environment for git test invocations."""
    env = os.environ.copy()
    for key in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_OBJECT_DIRECTORY",
        "GIT_ALTERNATE_OBJECT_DIRECTORIES",
        "GIT_DEFAULT_REF_FORMAT",
        "GIT_AUTHOR_NAME",
        "GIT_AUTHOR_EMAIL",
        "GIT_AUTHOR_DATE",
        "GIT_COMMITTER_NAME",
        "GIT_COMMITTER_EMAIL",
        "GIT_COMMITTER_DATE",
        "GIT_EDITOR",
        "VISUAL",
        "EDITOR",
    ):
        env.pop(key, None)
    env["LC_ALL"] = "C"
    if extra:
        env.update(extra)
    return env


class GitEditTestCase(unittest.TestCase):
    """Base test case providing git plumbing helpers and strict verification."""

    def setUp(self) -> None:
        self.temp_dir = tempfile.TemporaryDirectory()
        self.root = Path(self.temp_dir.name)
        self.repo = self.root / "repo"
        self.repo.mkdir()
        self._init_repo(self.repo)

    def tearDown(self) -> None:
        self.temp_dir.cleanup()

    def _run_git(
        self,
        repo: Path,
        args: list[str],
        *,
        input_bytes: bytes | None = None,
        env: dict[str, str] | None = None,
        check: bool = True,
    ) -> subprocess.CompletedProcess[bytes]:
        return subprocess.run(
            ["git", "-c", "safe.bareRepository=all", "-C", str(repo), *args],
            input=input_bytes,
            capture_output=True,
            env=_clean_git_env(env),
            check=check,
        )

    def _init_repo(
        self,
        repo: Path,
        *,
        bare: bool = False,
        object_format: str = "sha1",
        ref_format: str | None = None,
    ) -> None:
        cmd = ["git"]
        if ref_format is not None:
            cmd.extend(["-c", f"init.defaultRefFormat={ref_format}"])
        cmd.extend(["init", "-b", "main"])
        if object_format != "sha1":
            cmd.append(f"--object-format={object_format}")
        if bare:
            cmd.append("--bare")
        cmd.append(str(repo))
        subprocess.run(
            cmd,
            capture_output=True,
            env=_clean_git_env(),
            check=True,
        )
        self._run_git(repo, ["config", "user.name", "Initial Author"])
        self._run_git(repo, ["config", "user.email", "author@example.com"])
        self._run_git(repo, ["config", "commit.gpgsign", "false"])
        self._run_git(repo, ["config", "tag.gpgsign", "false"])

    def _commit_file(
        self,
        repo: Path,
        rel_path: str,
        content: str,
        message: str,
        *,
        author_name: str = "Alice Example",
        author_email: str = "alice@example.com",
        author_date: str = "1700000000 +0000",
        committer_name: str = "Bob Example",
        committer_email: str = "bob@example.com",
        committer_date: str = "1700000100 +0000",
    ) -> str:
        target = repo / rel_path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        self._run_git(repo, ["add", rel_path])
        env = {
            "GIT_AUTHOR_NAME": author_name,
            "GIT_AUTHOR_EMAIL": author_email,
            "GIT_AUTHOR_DATE": author_date,
            "GIT_COMMITTER_NAME": committer_name,
            "GIT_COMMITTER_EMAIL": committer_email,
            "GIT_COMMITTER_DATE": committer_date,
        }
        self._run_git(repo, ["commit", "-m", message], env=env)
        return self._rev_parse(repo, "HEAD")

    def _hash_commit(self, repo: Path, raw_bytes: bytes) -> str:
        res = self._run_git(
            repo,
            ["hash-object", "-t", "commit", "-w", "--stdin"],
            input_bytes=raw_bytes,
        )
        return res.stdout.decode("ascii").strip()

    def _hash_tag(self, repo: Path, raw_bytes: bytes) -> str:
        res = self._run_git(
            repo,
            ["hash-object", "-t", "tag", "-w", "--stdin"],
            input_bytes=raw_bytes,
        )
        return res.stdout.decode("ascii").strip()

    def _rev_parse(self, repo: Path, rev: str) -> str:
        res = self._run_git(repo, ["rev-parse", rev])
        return res.stdout.decode("ascii").strip()

    def _cat_file(self, repo: Path, oid: str, obj_type: str = "commit") -> bytes:
        return self._run_git(repo, ["cat-file", obj_type, oid]).stdout

    def _git_dir(self, repo: Path) -> Path:
        res = self._run_git(repo, ["rev-parse", "--path-format=absolute", "--git-dir"])
        return Path(res.stdout.decode("utf-8").strip())

    def _loose_objects(self, repo: Path) -> set[str]:
        objects_dir = self._git_dir(repo) / "objects"
        found: set[str] = set()
        if not objects_dir.is_dir():
            return found
        for entry in objects_dir.iterdir():
            if len(entry.name) == 2 and entry.is_dir():
                for obj in entry.iterdir():
                    if obj.is_file():
                        found.add(entry.name + obj.name)
        return found

    def _assert_fsck(self, repo: Path) -> None:
        res = self._run_git(repo, ["fsck", "--full", "--strict"], check=False)
        self.assertEqual(
            res.returncode,
            0,
            msg=(
                f"git fsck failed:\n"
                f"stdout={res.stdout.decode('utf-8', 'replace')}\n"
                f"stderr={res.stderr.decode('utf-8', 'replace')}"
            ),
        )

    def _run_main(
        self,
        args: list[str],
        *,
        env: dict[str, str] | None = None,
        stdin_bytes: bytes | None = None,
    ) -> tuple[int, str, str]:
        stdout_buf = io.StringIO()
        stderr_buf = io.StringIO()
        patches: list[object] = [
            patch.dict(os.environ, _clean_git_env(env), clear=True),
            patch("sys.stdout", stdout_buf),
            patch("sys.stderr", stderr_buf),
        ]
        if stdin_bytes is not None:
            fake_stdin = io.TextIOWrapper(io.BytesIO(stdin_bytes), encoding="utf-8")
            patches.append(patch("sys.stdin", fake_stdin))
        for active_patch in patches:
            active_patch.start()  # type: ignore[attr-defined]
        try:
            code = main(args)
        finally:
            for active_patch in reversed(patches):
                active_patch.stop()  # type: ignore[attr-defined]
        return code, stdout_buf.getvalue(), stderr_buf.getvalue()

    def _make_editor_script(self, name: str, body: str) -> Path:
        script = self.root / name
        script.write_text(f"#!/usr/bin/env python3\n{body}\n", encoding="utf-8")
        script.chmod(script.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP)
        return script


class TestMetadataEditsAndBytePreservation(GitEditTestCase):
    """Covers single-field flags and exact byte-level preservation invariants."""

    def setUp(self) -> None:
        super().setUp()
        self.c1 = self._commit_file(
            self.repo,
            "a.txt",
            "one\n",
            "First commit\n",
            author_name="Orig Author",
            author_email="orig.author@example.com",
            author_date="1700000000 +0200",
            committer_name="Orig Committer",
            committer_email="orig.committer@example.com",
            committer_date="1700000050 -0500",
        )
        self.c2 = self._commit_file(
            self.repo,
            "b.txt",
            "two\n",
            "Second commit\n",
            author_name="Desc Author",
            author_email="desc.author@example.com",
            author_date="1700001000 +0300",
            committer_name="Desc Committer",
            committer_email="desc.committer@example.com",
            committer_date="1700001050 +0400",
        )
        self.c1_raw = self._cat_file(self.repo, self.c1)
        self.c2_raw = self._cat_file(self.repo, self.c2)

    def _assert_descendant_only_parent_changed(
        self,
        old_desc_raw: bytes,
        new_desc_oid: str,
        old_parent: str,
        new_parent: str,
    ) -> None:
        new_desc_raw = self._cat_file(self.repo, new_desc_oid)
        expected = old_desc_raw.replace(
            f"parent {old_parent}\n".encode("ascii"),
            f"parent {new_parent}\n".encode("ascii"),
            1,
        )
        self.assertEqual(new_desc_raw, expected)

    def test_author_name_preserves_other_bytes_and_descendant(self) -> None:
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "New Author", "-c", self.c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        new_c1_raw = self._cat_file(self.repo, new_c1)
        expected_c1 = self.c1_raw.replace(
            b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
            b"author New Author <orig.author@example.com> 1700000000 +0200\n",
            1,
        )
        self.assertEqual(new_c1_raw, expected_c1)
        self._assert_descendant_only_parent_changed(
            self.c2_raw, new_c2, self.c1, new_c1
        )
        self._assert_fsck(self.repo)

    def test_author_email_preserves_other_bytes(self) -> None:
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "new.author@example.org",
                "-c",
                self.c1,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = self.c1_raw.replace(
            b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
            b"author Orig Author <new.author@example.org> 1700000000 +0200\n",
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)
        self._assert_descendant_only_parent_changed(
            self.c2_raw, new_c2, self.c1, new_c1
        )
        self._assert_fsck(self.repo)

    def test_author_full_identity_preserves_epoch_and_tz(self) -> None:
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author",
                "Replaced Person <replaced@example.net>",
                "-c",
                self.c1,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = self.c1_raw.replace(
            b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
            b"author Replaced Person <replaced@example.net> 1700000000 +0200\n",
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)
        self._assert_fsck(self.repo)

    def test_author_date_iso_and_raw_preserves_name_and_email(self) -> None:
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-date",
                "2024-01-15T12:30:45-07:00",
                "-c",
                self.c1,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = self.c1_raw.replace(
            b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
            b"author Orig Author <orig.author@example.com> 1705347045 -0700\n",
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)

        code2, _, err2 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-date",
                "@1700000200 +0100",
                "-c",
                new_c1,
            ]
        )
        self.assertEqual(code2, 0, msg=err2)
        final_c1 = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"author Orig Author <orig.author@example.com> 1700000200 +0100\n",
            self._cat_file(self.repo, final_c1),
        )
        self._assert_fsck(self.repo)

    def test_author_tz_preserves_utc_epoch(self) -> None:
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-tz", "-08:00", "-c", self.c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = self.c1_raw.replace(
            b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
            b"author Orig Author <orig.author@example.com> 1700000000 -0800\n",
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)

        code2, _, err2 = self._run_main(
            ["-C", str(self.repo), "--author-tz", "-0300", "-c", new_c1]
        )
        self.assertEqual(code2, 0, msg=err2)
        final_c1 = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"author Orig Author <orig.author@example.com> 1700000000 -0300\n",
            self._cat_file(self.repo, final_c1),
        )
        self._assert_fsck(self.repo)

    def test_committer_name_email_identity_date_tz(self) -> None:
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--committer-name", "New Comm", "-c", self.c1]
        )
        self.assertEqual(code, 0, msg=err)
        c1_a = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"committer New Comm <orig.committer@example.com> 1700000050 -0500\n",
            self._cat_file(self.repo, c1_a),
        )

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--committer-email",
                "new.comm@example.com",
                "-c",
                c1_a,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        c1_b = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"committer New Comm <new.comm@example.com> 1700000050 -0500\n",
            self._cat_file(self.repo, c1_b),
        )

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--committer",
                "Full Comm <full.comm@example.org>",
                "-c",
                c1_b,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        c1_c = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"committer Full Comm <full.comm@example.org> 1700000050 -0500\n",
            self._cat_file(self.repo, c1_c),
        )

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--committer-date",
                "2024-01-15 19:30:45Z",
                "-c",
                c1_c,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        c1_d = self._rev_parse(self.repo, "HEAD~1")
        self.assertIn(
            b"committer Full Comm <full.comm@example.org> 1705347045 +0000\n",
            self._cat_file(self.repo, c1_d),
        )

        code, _, err = self._run_main(
            ["-C", str(self.repo), "--committer-tz", "+0900", "-c", c1_d]
        )
        self.assertEqual(code, 0, msg=err)
        c1_e = self._rev_parse(self.repo, "HEAD~1")
        expected = self.c1_raw.replace(
            b"committer Orig Committer <orig.committer@example.com> 1700000050 -0500\n",
            b"committer Full Comm <full.comm@example.org> 1705347045 +0900\n",
            1,
        )
        self.assertEqual(self._cat_file(self.repo, c1_e), expected)
        self._assert_fsck(self.repo)

    def test_message_m_appends_newline_and_rejects_empty(self) -> None:
        code_empty, _, _ = self._run_main(
            ["-C", str(self.repo), "-m", "   \n", "-c", self.c1]
        )
        self.assertNotEqual(code_empty, 0)

        code, _, err = self._run_main(
            ["-C", str(self.repo), "-m", "Updated subject", "-c", self.c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = self.c1_raw.replace(
            b"\n\nFirst commit\n", b"\n\nUpdated subject\n"
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)
        self._assert_descendant_only_parent_changed(
            self.c2_raw, new_c2, self.c1, new_c1
        )
        self._assert_fsck(self.repo)

    def test_message_file_and_stdin_preserve_exact_newlines(self) -> None:
        empty_file = self.root / "empty.txt"
        empty_file.write_bytes(b"  \n\n")
        code_empty, _, _ = self._run_main(
            ["-C", str(self.repo), "-F", str(empty_file), "-c", self.c1]
        )
        self.assertNotEqual(code_empty, 0)

        msg_file = self.root / "msg.txt"
        msg_file.write_bytes(b"Title line\n\nBody paragraph\n")
        code, _, err = self._run_main(
            ["-C", str(self.repo), "-F", str(msg_file), "-c", self.c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        self.assertTrue(
            self._cat_file(self.repo, new_c1).endswith(
                b"\n\nTitle line\n\nBody paragraph\n"
            )
        )

        # -F - preserves lack of trailing newline if exact
        code2, _, err2 = self._run_main(
            ["-C", str(self.repo), "-F", "-", "-c", "HEAD"],
            stdin_bytes=b"No trailing newline",
        )
        self.assertEqual(code2, 0, msg=err2)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(
            self._cat_file(self.repo, new_c2).endswith(b"\n\nNo trailing newline")
        )
        self._assert_fsck(self.repo)

    def test_message_editor_success_and_failures(self) -> None:
        ok_editor = self._make_editor_script(
            "ok_editor.py",
            (
                "import sys\n"
                "from pathlib import Path\n"
                "p = Path(sys.argv[1])\n"
                "p.write_text('Edited via script\\n', encoding='utf-8')\n"
            ),
        )
        code, _, err = self._run_main(
            ["-C", str(self.repo), "-e", "-c", self.c2],
            env={"GIT_EDITOR": str(ok_editor)},
        )
        self.assertEqual(code, 0, msg=err)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(
            self._cat_file(self.repo, new_c2).endswith(b"\n\nEdited via script\n")
        )

        # core.editor config works too
        cfg_editor = self._make_editor_script(
            "cfg_editor.py",
            (
                "import sys\n"
                "from pathlib import Path\n"
                "Path(sys.argv[1]).write_text('Edited via config\\n', "
                "encoding='utf-8')\n"
            ),
        )
        self._run_git(self.repo, ["config", "core.editor", str(cfg_editor)])
        code_cfg, _, err_cfg = self._run_main(
            ["-C", str(self.repo), "-e", "-c", new_c2]
        )
        self.assertEqual(code_cfg, 0, msg=err_cfg)
        new_c2 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(
            self._cat_file(self.repo, new_c2).endswith(b"\n\nEdited via config\n")
        )
        self._run_git(self.repo, ["config", "--unset", "core.editor"])

        # Non-zero exit from editor
        fail_editor = self._make_editor_script(
            "fail_editor.py", "import sys; sys.exit(2)"
        )
        code_fail, _, _ = self._run_main(
            ["-C", str(self.repo), "-e", "-c", new_c2],
            env={"GIT_EDITOR": str(fail_editor)},
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), new_c2)

        # Empty / whitespace-only result from editor
        empty_editor = self._make_editor_script(
            "empty_editor.py",
            (
                "import sys\n"
                "from pathlib import Path\n"
                "Path(sys.argv[1]).write_text('   \\n\\t\\n', encoding='utf-8')\n"
            ),
        )
        code_empty, _, _ = self._run_main(
            ["-C", str(self.repo), "-e", "-c", new_c2],
            env={"GIT_EDITOR": str(empty_editor)},
        )
        self.assertNotEqual(code_empty, 0)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), new_c2)

        # Non-TTY stdin/stdout without GIT_EDITOR override
        code_nontty, _, _ = self._run_main(
            ["-C", str(self.repo), "-e", "-c", new_c2],
        )
        self.assertNotEqual(code_nontty, 0)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), new_c2)
        self._assert_fsck(self.repo)

    def test_message_replace_and_regex_with_range_selector(self) -> None:
        c3 = self._commit_file(
            self.repo, "c.txt", "three\n", "Keep untouched message\n"
        )
        c3_raw_before = self._cat_file(self.repo, c3)

        # --replace matches c1 & c2 (both contain "commit"), leaves c3 alone
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--replace",
                "commit",
                "change",
                "--root",
                "HEAD",
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_c3 = self._rev_parse(self.repo, "HEAD")
        new_c2 = self._rev_parse(self.repo, "HEAD~1")
        new_c1 = self._rev_parse(self.repo, "HEAD~2")
        self.assertTrue(
            self._cat_file(self.repo, new_c1).endswith(b"\n\nFirst change\n")
        )
        self.assertTrue(
            self._cat_file(self.repo, new_c2).endswith(b"\n\nSecond change\n")
        )
        self._assert_descendant_only_parent_changed(
            c3_raw_before, new_c3, self.c2, new_c2
        )

        # --regex on -r <new_c1>..<new_c3> edits only c2 and c3 (excluding new_c1)
        code2, _, err2 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--regex",
                r"Second (change)",
                r"Updated \1",
                "-r",
                f"{new_c1}..{new_c3}",
            ]
        )
        self.assertEqual(code2, 0, msg=err2)
        self.assertEqual(self._rev_parse(self.repo, "HEAD~2"), new_c1)
        self.assertTrue(
            self._cat_file(self.repo, self._rev_parse(self.repo, "HEAD~1")).endswith(
                b"\n\nUpdated change\n"
            )
        )

        # Empty --replace OLD, invalid --regex, or blanking out a message fail fast
        for bad_args in (
            ["-C", str(self.repo), "--replace", "", "X", "--all"],
            ["-C", str(self.repo), "--regex", "[unclosed", "X", "--all"],
            [
                "-C",
                str(self.repo),
                "--replace",
                "First change",
                "  ",
                "-c",
                new_c1,
            ],
        ):
            bad_code, _, _ = self._run_main(bad_args)
            self.assertNotEqual(bad_code, 0, msg=f"Expected failure: {bad_args}")
        self._assert_fsck(self.repo)


class TestGraphTopologies(GitEditTestCase):
    """Tests root edits, forks, diamond/criss-cross/octopus/evil merges, worktrees."""

    def test_multi_branch_fork_shared_ancestor(self) -> None:
        base = self._commit_file(self.repo, "base.txt", "base\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "feature"])
        feat = self._commit_file(self.repo, "feat.txt", "f\n", "Feature\n")
        self._run_git(self.repo, ["checkout", "main"])
        main_tip = self._commit_file(self.repo, "main.txt", "m\n", "Main\n")

        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Shared Author", "-c", base]
        )
        self.assertEqual(code, 0, msg=err)

        new_main = self._rev_parse(self.repo, "main")
        new_feat = self._rev_parse(self.repo, "feature")
        self.assertNotEqual(new_main, main_tip)
        self.assertNotEqual(new_feat, feat)
        self.assertEqual(
            self._rev_parse(self.repo, "main~1"),
            self._rev_parse(self.repo, "feature~1"),
        )
        self._assert_fsck(self.repo)

    def test_diamond_and_evil_merge_preserves_tree_and_parent_order(self) -> None:
        base = self._commit_file(self.repo, "base.txt", "base\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "side"])
        side = self._commit_file(self.repo, "side.txt", "side\n", "Side\n")
        self._run_git(self.repo, ["checkout", "main"])
        left = self._commit_file(self.repo, "left.txt", "left\n", "Left\n")

        # Create an evil merge whose tree differs from both left and side
        self._run_git(self.repo, ["merge", "--no-commit", "--no-ff", "side"])
        (self.repo / "evil.txt").write_text("custom merge content\n", encoding="utf-8")
        self._run_git(self.repo, ["add", "evil.txt"])
        self._run_git(self.repo, ["commit", "-m", "Evil diamond merge"])
        evil_oid = self._rev_parse(self.repo, "HEAD")
        evil_tree = self._rev_parse(self.repo, "HEAD^{tree}")

        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Updated Base", "-c", base]
        )
        self.assertEqual(code, 0, msg=err)

        new_evil = self._rev_parse(self.repo, "HEAD")
        self.assertNotEqual(new_evil, evil_oid)
        self.assertEqual(self._rev_parse(self.repo, "HEAD^{tree}"), evil_tree)
        self.assertEqual(
            self._rev_parse(self.repo, "HEAD^1^1"),
            self._rev_parse(self.repo, "HEAD^2^1"),
        )
        self.assertNotEqual(self._rev_parse(self.repo, "HEAD^1"), left)
        self.assertNotEqual(self._rev_parse(self.repo, "HEAD^2"), side)
        self._assert_fsck(self.repo)

    def test_crisscross_and_octopus_merges(self) -> None:
        base = self._commit_file(self.repo, "base.txt", "0\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "b1"])
        c_b1 = self._commit_file(self.repo, "b1.txt", "1\n", "B1\n")
        self._run_git(self.repo, ["checkout", "main"])
        c_m1 = self._commit_file(self.repo, "m1.txt", "1\n", "M1\n")

        # Criss-cross: b2 merges m1, m2 merges b1
        self._run_git(self.repo, ["checkout", "-b", "b2", c_b1])
        self._run_git(self.repo, ["merge", "--no-ff", "-m", "B2 merges M1", c_m1])
        c_b2 = self._rev_parse(self.repo, "HEAD")

        self._run_git(self.repo, ["checkout", "main"])
        self._run_git(self.repo, ["merge", "--no-ff", "-m", "M2 merges B1", c_b1])
        c_m2 = self._rev_parse(self.repo, "HEAD")

        # Octopus merge with 3 parents
        self._run_git(self.repo, ["checkout", "-b", "b3", base])
        c_b3 = self._commit_file(self.repo, "b3.txt", "3\n", "B3\n")
        self._run_git(self.repo, ["checkout", "main"])
        self._run_git(
            self.repo,
            ["merge", "--no-ff", "-m", "Octopus", c_b2, c_b3],
        )
        octo_oid = self._rev_parse(self.repo, "HEAD")
        octo_raw = self._cat_file(self.repo, octo_oid)
        self.assertEqual(octo_raw.count(b"\nparent "), 3)

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--committer-email",
                "new@example.org",
                "--root",
                "HEAD",
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_octo = self._rev_parse(self.repo, "HEAD")
        self.assertNotEqual(new_octo, octo_oid)
        new_octo_raw = self._cat_file(self.repo, new_octo)
        self.assertEqual(new_octo_raw.count(b"\nparent "), 3)
        self.assertNotEqual(self._rev_parse(self.repo, "HEAD^1"), c_m2)
        self.assertNotEqual(self._rev_parse(self.repo, "HEAD^2"), c_b2)
        self.assertNotEqual(self._rev_parse(self.repo, "HEAD^3"), c_b3)
        self._assert_fsck(self.repo)

    def test_empty_commit_and_detached_head(self) -> None:
        self._commit_file(self.repo, "a.txt", "a\n", "Init\n")
        self._run_git(self.repo, ["commit", "--allow-empty", "-m", "Empty step"])
        empty_oid = self._rev_parse(self.repo, "HEAD")
        self._run_git(self.repo, ["checkout", "--detach", "HEAD"])

        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Detached Author", "-c", empty_oid]
        )
        self.assertEqual(code, 0, msg=err)
        sym = self._run_git(self.repo, ["symbolic-ref", "-q", "HEAD"], check=False)
        self.assertNotEqual(sym.returncode, 0)
        new_head = self._rev_parse(self.repo, "HEAD")
        self.assertNotEqual(new_head, empty_oid)
        self.assertIn(b"author Detached Author ", self._cat_file(self.repo, new_head))
        self._assert_fsck(self.repo)

    def test_bare_repository(self) -> None:
        self._commit_file(self.repo, "a.txt", "a\n", "Init\n")
        bare = self.root / "bare.git"
        subprocess.run(
            ["git", "clone", "--bare", str(self.repo), str(bare)],
            capture_output=True,
            env=_clean_git_env(),
            check=True,
        )
        old_oid = self._rev_parse(bare, "HEAD")
        code, _, err = self._run_main(
            ["-C", str(bare), "--author-name", "Bare Author", "-c", old_oid]
        )
        self.assertEqual(code, 0, msg=err)
        new_oid = self._rev_parse(bare, "HEAD")
        self.assertNotEqual(new_oid, old_oid)
        self.assertIn(b"author Bare Author ", self._cat_file(bare, new_oid))

        code_env, _, err_env = self._run_main(
            ["--author-name", "Bare Env Author", "-c", new_oid],
            env={"GIT_DIR": str(bare)},
        )
        self.assertEqual(code_env, 0, msg=err_env)
        env_oid = self._rev_parse(bare, "HEAD")
        self.assertIn(b"author Bare Env Author ", self._cat_file(bare, env_oid))
        self._assert_fsck(bare)

    def test_linked_worktree(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        wt = self.root / "wt"
        self._run_git(self.repo, ["worktree", "add", "-b", "wt-branch", str(wt)])
        c2 = self._commit_file(wt, "wt.txt", "w\n", "WT commit\n")

        code, _, err = self._run_main(
            ["-C", str(wt), "--author-name", "WT Author", "-c", c1]
        )
        self.assertEqual(code, 0, msg=err)
        self.assertNotEqual(self._rev_parse(wt, "HEAD"), c2)
        self.assertEqual(
            self._rev_parse(self.repo, "main"),
            self._rev_parse(wt, "HEAD~1"),
        )
        self._assert_fsck(self.repo)

    def test_sha256_repository(self) -> None:
        sha256_repo = self.root / "sha256_repo"
        sha256_repo.mkdir()
        self._init_repo(sha256_repo, object_format="sha256")
        c1 = self._commit_file(sha256_repo, "s.txt", "sha256\n", "SHA256 init\n")
        self.assertEqual(len(c1), 64)

        code, _, err = self._run_main(
            ["-C", str(sha256_repo), "--author-name", "SHA256 User", "-c", c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(sha256_repo, "HEAD")
        self.assertEqual(len(new_c1), 64)
        self.assertNotEqual(new_c1, c1)
        raw = self._cat_file(sha256_repo, new_c1)
        expected_hash = hashlib.sha256(
            f"commit {len(raw)}\x00".encode("ascii") + raw
        ).hexdigest()
        self.assertEqual(new_c1, expected_hash)
        self._assert_fsck(sha256_repo)


class TestHeadersAndEncodings(GitEditTestCase):
    """Tests non-UTF8 encoding headers, mergetags, and custom headers."""

    def test_latin1_encoding_preserves_bytes_and_fails_unencodable(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{c1}^{{tree}}")
        raw_latin1 = (
            f"tree {tree}\nparent {c1}\n".encode("ascii")
            + b"author Ren\xe9 Example <rene@example.com> 1700000100 +0000\n"
            + b"committer Bob <bob@example.com> 1700000100 +0000\n"
            + b"encoding ISO-8859-1\n"
            + b"\n"
            + b"Caf\xe9 fix\n"
        )
        latin1_oid = self._hash_commit(self.repo, raw_latin1)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", latin1_oid])

        # Email edit preserves raw Latin-1 author name and message bytes
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "new.rene@example.org",
                "-c",
                latin1_oid,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        oid_after_email = self._rev_parse(self.repo, "HEAD")
        raw_after_email = self._cat_file(self.repo, oid_after_email)
        self.assertIn(b"author Ren\xe9 Example <new.rene@example.org>", raw_after_email)
        self.assertTrue(raw_after_email.endswith(b"\n\nCaf\xe9 fix\n"))

        # Author-name edit with encodable Latin-1 encodes properly as ISO-8859-1
        code2, _, err2 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Jos\xe9 Example",
                "-c",
                oid_after_email,
            ]
        )
        self.assertEqual(code2, 0, msg=err2)
        oid_after_name = self._rev_parse(self.repo, "HEAD")
        self.assertIn(
            b"author Jos\xe9 Example <new.rene@example.org>",
            self._cat_file(self.repo, oid_after_name),
        )

        # Unencodable character in ISO-8859-1 fails fast without mutation
        code3, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "-m",
                "Snowman \u2603",
                "-c",
                oid_after_name,
            ]
        )
        self.assertNotEqual(code3, 0)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), oid_after_name)
        self._assert_fsck(self.repo)

    def test_custom_headers_preserved_in_exact_order(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{c1}^{{tree}}")
        raw = (
            f"tree {tree}\nparent {c1}\n"
            "author Alice <alice@example.com> 1700000100 +0000\n"
            "committer Bob <bob@example.com> 1700000100 +0000\n"
            "x-custom-one first\n"
            "x-multiline line1\n"
            " line2\n"
            "x-custom-two second\n"
            "\n"
            "Custom header commit\n"
        ).encode()
        oid = self._hash_commit(self.repo, raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", oid])

        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Alice Two", "-c", oid]
        )
        self.assertEqual(code, 0, msg=err)
        new_raw = self._cat_file(self.repo, self._rev_parse(self.repo, "HEAD"))
        expected = raw.replace(b"author Alice ", b"author Alice Two ", 1)
        self.assertEqual(new_raw, expected)
        self._assert_fsck(self.repo)

    def test_mergetag_untouched_vs_rewritten_parent(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "side"])
        side = self._commit_file(self.repo, "s.txt", "s\n", "Side\n")
        tag_raw = (
            f"object {side}\n"
            "type commit\n"
            "tag v-side\n"
            "tagger Tagger <tagger@example.com> 1700000200 +0000\n"
            "\n"
            "Side release\n"
        ).encode()
        self._run_git(self.repo, ["checkout", "main"])
        main_c = self._commit_file(self.repo, "m.txt", "m\n", "Main\n")
        tree = self._rev_parse(self.repo, f"{main_c}^{{tree}}")

        indented_tag = "\n ".join(tag_raw.decode("utf-8").rstrip("\n").splitlines())
        merge_raw = (
            f"tree {tree}\n"
            f"parent {main_c}\n"
            f"parent {side}\n"
            "author Alice <alice@example.com> 1700000300 +0000\n"
            "committer Bob <bob@example.com> 1700000300 +0000\n"
            f"mergetag {indented_tag}\n"
            "\n"
            "Merge v-side\n"
        ).encode()
        merge_oid = self._hash_commit(self.repo, merge_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", merge_oid])

        # Rewriting main_c only leaves side untouched, so mergetag is preserved
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Main Edited", "-c", main_c]
        )
        self.assertEqual(code, 0, msg=err)
        new_merge = self._rev_parse(self.repo, "main")
        self.assertIn(
            f"mergetag object {side}\n".encode("ascii"),
            self._cat_file(self.repo, new_merge),
        )

        # Rewriting base changes side; without --rewrite-tags it must fail fast
        code_fail, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Base Edited", "-c", base]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._rev_parse(self.repo, "main"), new_merge)

        # With --rewrite-tags, mergetag embeds updated side OID
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base Edited",
                "-c",
                base,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        final_merge = self._rev_parse(self.repo, "main")
        new_side = self._rev_parse(self.repo, "main^2")
        self.assertIn(
            f"mergetag object {new_side}\n".encode("ascii"),
            self._cat_file(self.repo, final_merge),
        )
        self._assert_fsck(self.repo)

    def test_signed_mergetag_requires_strip_signatures(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "side"])
        side = self._commit_file(self.repo, "s.txt", "s\n", "Side\n")
        signed_tag_raw = (
            f"object {side}\n"
            "type commit\n"
            "tag v-signed\n"
            "tagger Tagger <tagger@example.com> 1700000200 +0000\n"
            "\n"
            "Signed side\n"
            "-----BEGIN PGP SIGNATURE-----\n"
            "iQIz\n"
            "-----END PGP SIGNATURE-----\n"
        ).encode()
        self._run_git(self.repo, ["checkout", "main"])
        main_c = self._commit_file(self.repo, "m.txt", "m\n", "Main\n")
        tree = self._rev_parse(self.repo, f"{main_c}^{{tree}}")
        indented = "\n ".join(signed_tag_raw.decode("utf-8").rstrip("\n").splitlines())
        merge_raw = (
            f"tree {tree}\n"
            f"parent {main_c}\n"
            f"parent {side}\n"
            "author Alice <alice@example.com> 1700000300 +0000\n"
            "committer Bob <bob@example.com> 1700000300 +0000\n"
            f"mergetag {indented}\n"
            "\n"
            "Merge signed v-signed\n"
        ).encode()
        merge_oid = self._hash_commit(self.repo, merge_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", merge_oid])

        code_fail, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base Edited",
                "-c",
                base,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._rev_parse(self.repo, "main"), merge_oid)

        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base Edited",
                "-c",
                base,
                "--rewrite-tags",
                "--strip-signatures",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        final_raw = self._cat_file(self.repo, self._rev_parse(self.repo, "main"))
        self.assertNotIn(b"-----BEGIN PGP SIGNATURE-----", final_raw)
        self._assert_fsck(self.repo)


class TestTagsAndSignatures(GitEditTestCase):
    """Tests lightweight tags, annotated tags, chained tags, and signatures."""

    def test_tags_require_rewrite_tags_and_handle_chained_tags(self) -> None:
        c0 = self._commit_file(self.repo, "0.txt", "0\n", "Root\n")
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "First\n")
        self._run_git(self.repo, ["tag", "v1-light", c1])
        self._run_git(self.repo, ["tag", "-a", "v1-annot", "-m", "Annot", c1])
        annot_oid = self._rev_parse(self.repo, "v1-annot")

        # Chained tag pointing to untouched c0 does NOT block edits to c1
        untouched_annot = self._hash_tag(
            self.repo,
            (
                f"object {c0}\n"
                "type commit\n"
                "tag v0-annot\n"
                "tagger Tagger <tagger@example.com> 1700000499 +0000\n"
                "\n"
                "Untouched annot\n"
            ).encode(),
        )
        untouched_chain = self._hash_tag(
            self.repo,
            (
                f"object {untouched_annot}\n"
                "type tag\n"
                "tag v0-chain\n"
                "tagger Tagger <tagger@example.com> 1700000500 +0000\n"
                "\n"
                "Untouched chained tag\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/tags/v0-chain", untouched_chain])

        # Default fails fast with zero loose objects written
        before_objs = self._loose_objects(self.repo)
        code_fail, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Tagged Author", "-c", c1]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # With --rewrite-tags, lightweight + 1-level annotated tags update cleanly
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Tagged Author",
                "-c",
                c1,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        new_c1 = self._rev_parse(self.repo, "HEAD")
        self.assertEqual(self._rev_parse(self.repo, "v1-light"), new_c1)
        new_annot = self._rev_parse(self.repo, "v1-annot")
        self.assertNotEqual(new_annot, annot_oid)
        self.assertEqual(self._rev_parse(self.repo, "v1-annot^{commit}"), new_c1)
        self.assertEqual(self._rev_parse(self.repo, "v0-chain"), untouched_chain)

        # Nested tag-of-tag pointing to an affected commit fails fast
        chain_raw = (
            f"object {new_annot}\n"
            "type tag\n"
            "tag v1-chain\n"
            "tagger Tagger <tagger@example.com> 1700000501 +0000\n"
            "\n"
            "Affected chained tag\n"
        ).encode()
        chain_oid = self._hash_tag(self.repo, chain_raw)
        self._run_git(self.repo, ["update-ref", "refs/tags/v1-chain", chain_oid])

        before_chain_objs = self._loose_objects(self.repo)
        code_chain, _, err_chain = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Chain Blocked",
                "-c",
                new_c1,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_chain, 0)
        self.assertIn("tag-of-tag", err_chain.lower())
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), new_c1)
        self.assertEqual(self._loose_objects(self.repo), before_chain_objs)

        # Depth-3 tag chain pointing to an affected commit also fails fast
        chain3_oid = self._hash_tag(
            self.repo,
            (
                f"object {chain_oid}\n"
                "type tag\n"
                "tag v1-chain-3\n"
                "tagger Tagger <tagger@example.com> 1700000502 +0000\n"
                "\n"
                "Depth-3 chained tag\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "-d", "refs/tags/v1-chain"])
        self._run_git(self.repo, ["update-ref", "refs/tags/v1-chain-3", chain3_oid])
        code_chain3, _, err_chain3 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Chain3 Blocked",
                "-c",
                new_c1,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_chain3, 0)
        self.assertIn("tag-of-tag", err_chain3.lower())
        self._run_git(self.repo, ["update-ref", "-d", "refs/tags/v1-chain-3"])

        # Commit reachable only via a nested tag-of-tag reports tag reachability
        tree = self._rev_parse(self.repo, f"{new_c1}^{{tree}}")
        only_oid = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                "author A <a@example.com> 1700000503 +0000\n"
                "committer B <b@example.com> 1700000503 +0000\n"
                "\n"
                "Tag-of-tag only\n"
            ).encode(),
        )
        only_inner = self._hash_tag(
            self.repo,
            (
                f"object {only_oid}\n"
                "type commit\n"
                "tag only-inner\n"
                "tagger Tagger <tagger@example.com> 1700000503 +0000\n"
                "\n"
                "Inner\n"
            ).encode(),
        )
        only_outer = self._hash_tag(
            self.repo,
            (
                f"object {only_inner}\n"
                "type tag\n"
                "tag only-outer\n"
                "tagger Tagger <tagger@example.com> 1700000504 +0000\n"
                "\n"
                "Outer\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/tags/only-outer", only_outer])

        code_only_no_flag, _, err_only_no_flag = self._run_main(
            ["-C", str(self.repo), "--author-name", "Only Edited", "-c", only_oid]
        )
        self.assertNotEqual(code_only_no_flag, 0)
        self.assertIn("only reachable via tags", err_only_no_flag.lower())

        code_only_flag, _, err_only_flag = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Only Edited",
                "-c",
                only_oid,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_only_flag, 0)
        self.assertIn("tag-of-tag", err_only_flag.lower())

        # Tag-of-tag pointing to a blob does not block commit rewrites
        blob_oid = (
            self._run_git(
                self.repo,
                ["hash-object", "-t", "blob", "-w", "--stdin"],
                input_bytes=b"payload\n",
            )
            .stdout.decode("ascii")
            .strip()
        )
        blob_inner = self._hash_tag(
            self.repo,
            (
                f"object {blob_oid}\n"
                "type blob\n"
                "tag blob-inner\n"
                "tagger Tagger <tagger@example.com> 1700000505 +0000\n"
                "\n"
                "Blob inner\n"
            ).encode(),
        )
        blob_outer = self._hash_tag(
            self.repo,
            (
                f"object {blob_inner}\n"
                "type tag\n"
                "tag blob-outer\n"
                "tagger Tagger <tagger@example.com> 1700000506 +0000\n"
                "\n"
                "Blob outer\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/tags/blob-outer", blob_outer])
        code_blob, _, err_blob = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Blob Chain OK",
                "-c",
                new_c1,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code_blob, 0, msg=err_blob)
        self._assert_fsck(self.repo)

    def test_gpgsig_and_signed_tags_fail_fast_unless_stripped(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{c1}^{{tree}}")
        signed_raw = (
            f"tree {tree}\n"
            f"parent {c1}\n"
            "author Alice <alice@example.com> 1700000100 +0000\n"
            "committer Bob <bob@example.com> 1700000100 +0000\n"
            "gpgsig -----BEGIN PGP SIGNATURE-----\n"
            " \n"
            " iQIzBAABCAAdFiEE\n"
            " -----END PGP SIGNATURE-----\n"
            "\n"
            "Signed commit\n"
        ).encode()
        signed_oid = self._hash_commit(self.repo, signed_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", signed_oid])

        ssh_tag_raw = (
            f"object {signed_oid}\n"
            "type commit\n"
            "tag v-ssh\n"
            "tagger Tagger <tagger@example.com> 1700000200 +0000\n"
            "\n"
            "SSH signed tag\n"
            "-----BEGIN SSH SIGNATURE-----\n"
            "U1NIU0lH\n"
            "-----END SSH SIGNATURE-----\n"
        ).encode()
        ssh_tag_oid = self._hash_tag(self.repo, ssh_tag_raw)
        self._run_git(self.repo, ["update-ref", "refs/tags/v-ssh", ssh_tag_oid])

        pgp_tag_raw = (
            f"object {signed_oid}\n"
            "type commit\n"
            "tag v-pgp\n"
            "tagger Tagger <tagger@example.com> 1700000201 +0000\n"
            "\n"
            "PGP signed tag\n"
            "-----BEGIN PGP SIGNATURE-----\n"
            "iQIz\n"
            "-----END PGP SIGNATURE-----\n"
        ).encode()
        pgp_tag_oid = self._hash_tag(self.repo, pgp_tag_raw)
        self._run_git(self.repo, ["update-ref", "refs/tags/v-pgp", pgp_tag_oid])

        before_objs = self._loose_objects(self.repo)
        # Fails without --strip-signatures
        code_fail, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Stripped Author",
                "-c",
                signed_oid,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Succeeds with --rewrite-tags --strip-signatures
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Stripped Author",
                "-c",
                signed_oid,
                "--rewrite-tags",
                "--strip-signatures",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        new_c = self._rev_parse(self.repo, "HEAD")
        new_c_raw = self._cat_file(self.repo, new_c)
        self.assertNotIn(b"gpgsig", new_c_raw)
        self.assertNotIn(
            b"-----BEGIN SSH SIGNATURE-----",
            self._cat_file(self.repo, self._rev_parse(self.repo, "v-ssh"), "tag"),
        )
        self.assertNotIn(
            b"-----BEGIN PGP SIGNATURE-----",
            self._cat_file(self.repo, self._rev_parse(self.repo, "v-pgp"), "tag"),
        )
        self._assert_fsck(self.repo)

    def test_gpgsig_sha256_header_stripped_with_flag(self) -> None:
        sha256_repo = self.root / "sha256_sig"
        sha256_repo.mkdir()
        self._init_repo(sha256_repo, object_format="sha256")
        c1 = self._commit_file(sha256_repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(sha256_repo, f"{c1}^{{tree}}")
        signed_raw = (
            f"tree {tree}\n"
            f"parent {c1}\n"
            "author Alice <alice@example.com> 1700000100 +0000\n"
            "committer Bob <bob@example.com> 1700000100 +0000\n"
            "gpgsig-sha256 -----BEGIN PGP SIGNATURE-----\n"
            " \n"
            " iQIzBAABCAAdFiEE\n"
            " -----END PGP SIGNATURE-----\n"
            "\n"
            "Signed sha256 commit\n"
        ).encode()
        signed_oid = self._hash_commit(sha256_repo, signed_raw)
        self._run_git(sha256_repo, ["update-ref", "refs/heads/main", signed_oid])

        code_fail, _, _ = self._run_main(
            ["-C", str(sha256_repo), "--author-name", "X", "-c", signed_oid]
        )
        self.assertNotEqual(code_fail, 0)

        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(sha256_repo),
                "--author-name",
                "X",
                "-c",
                signed_oid,
                "--strip-signatures",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        self.assertNotIn(
            b"gpgsig-sha256",
            self._cat_file(sha256_repo, self._rev_parse(sha256_repo, "HEAD")),
        )
        self._assert_fsck(sha256_repo)


class TestPreflightAndCli(GitEditTestCase):
    """Tests pre-flight gates, validation rejections, idempotency, and CLI."""

    def test_dirty_index_and_worktree_vs_allow_dirty_vs_untracked(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Init\n")

        # Untracked file is always allowed without --allow-dirty
        (self.repo / "untracked.txt").write_text("hi\n", encoding="utf-8")
        code_untracked, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Untracked OK", "-c", c1]
        )
        self.assertEqual(code_untracked, 0, msg=err)
        c1 = self._rev_parse(self.repo, "HEAD")

        # Staged index change rejected without --allow-dirty
        (self.repo / "staged.txt").write_text("staged\n", encoding="utf-8")
        self._run_git(self.repo, ["add", "staged.txt"])
        code_staged, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked Staged", "-c", c1]
        )
        self.assertNotEqual(code_staged, 0)
        self._run_git(self.repo, ["reset", "HEAD", "--", "staged.txt"])
        (self.repo / "staged.txt").unlink()

        # Tracked worktree modification rejected without --allow-dirty
        (self.repo / "a.txt").write_text("modified\n", encoding="utf-8")
        code_dirty, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked", "-c", c1]
        )
        self.assertNotEqual(code_dirty, 0)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), c1)

        # Allowed with --allow-dirty
        code_allow, _, err_allow = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Allowed Dirty",
                "-c",
                c1,
                "--allow-dirty",
            ]
        )
        self.assertEqual(code_allow, 0, msg=err_allow)
        self._assert_fsck(self.repo)

    def test_in_progress_ops_rejected_even_with_allow_dirty(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Init\n")
        wt = self.root / "wt"
        self._run_git(self.repo, ["worktree", "add", "-b", "wt-b", str(wt)])

        for marker in (
            "rebase-merge",
            "rebase-apply",
            "MERGE_HEAD",
            "CHERRY_PICK_HEAD",
            "REVERT_HEAD",
            "BISECT_LOG",
        ):
            git_dir = self._git_dir(self.repo)
            marker_path = git_dir / marker
            if marker.startswith("rebase-"):
                marker_path.mkdir()
            else:
                marker_path.write_text(f"{c1}\n", encoding="ascii")
            code, _, _ = self._run_main(
                [
                    "-C",
                    str(self.repo),
                    "--author-name",
                    "Blocked",
                    "-c",
                    c1,
                    "--allow-dirty",
                ]
            )
            self.assertNotEqual(code, 0, msg=f"Should reject {marker} in main repo")
            if marker_path.is_dir():
                marker_path.rmdir()
            else:
                marker_path.unlink()

            wt_git_dir = self._git_dir(wt)
            wt_marker = wt_git_dir / marker
            if marker.startswith("rebase-"):
                wt_marker.mkdir()
            else:
                wt_marker.write_text(f"{c1}\n", encoding="ascii")
            code_wt, _, _ = self._run_main(
                [
                    "-C",
                    str(self.repo),
                    "--author-name",
                    "Blocked",
                    "-c",
                    c1,
                    "--allow-dirty",
                ]
            )
            self.assertNotEqual(code_wt, 0, msg=f"Should reject {marker} in worktree")
            if wt_marker.is_dir():
                wt_marker.rmdir()
            else:
                wt_marker.unlink()

    def test_shallow_grafts_and_replace_refs_rejected(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "First\n")
        c2 = self._commit_file(self.repo, "b.txt", "b\n", "Second\n")
        git_dir = self._git_dir(self.repo)

        # Comment-only info/grafts is allowed; active graft line is rejected
        grafts = git_dir / "info" / "grafts"
        grafts.parent.mkdir(parents=True, exist_ok=True)
        grafts.write_text("# comment line\n\n", encoding="ascii")
        code_gc, _, err_gc = self._run_main(
            ["-C", str(self.repo), "--author-name", "Comment OK", "-c", c2]
        )
        self.assertEqual(code_gc, 0, msg=err_gc)
        c2 = self._rev_parse(self.repo, "HEAD")

        grafts.write_text(f"{c2} {c1}\n", encoding="ascii")
        code_g, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", c2]
        )
        self.assertNotEqual(code_g, 0)
        grafts.unlink()

        # shallow boundary
        shallow = git_dir / "shallow"
        shallow.write_text(f"{c2}\n", encoding="ascii")
        code_s, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", c2]
        )
        self.assertNotEqual(code_s, 0)
        shallow.unlink()

        # refs/replace (both replaced key and replacement target are rejected)
        self._run_git(self.repo, ["replace", c2, c1])
        code_r, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", c2]
        )
        self.assertNotEqual(code_r, 0)
        self._run_git(self.repo, ["replace", "-d", c2])

        self._run_git(self.repo, ["replace", c1, c2])
        before_target_objs = self._loose_objects(self.repo)
        code_rt, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", c2]
        )
        self.assertNotEqual(code_rt, 0)
        self.assertEqual(self._loose_objects(self.repo), before_target_objs)
        self._run_git(self.repo, ["replace", "-d", c1])

        # Unrelated replace ref does not block editing c2
        c0_tree = self._rev_parse(self.repo, f"{c1}^{{tree}}")
        unrelated = self._hash_commit(
            self.repo,
            (
                f"tree {c0_tree}\n"
                "author U <u@example.com> 1700000000 +0000\n"
                "committer U <u@example.com> 1700000000 +0000\n\nUnrelated\n"
            ).encode(),
        )
        self._run_git(self.repo, ["replace", c1, unrelated])
        code_ru, _, err_ru = self._run_main(
            ["-C", str(self.repo), "--author-name", "Unrelated OK", "-c", c2]
        )
        self.assertEqual(code_ru, 0, msg=err_ru)

    def test_selector_and_validation_rejections(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "First\n")
        c2 = self._commit_file(self.repo, "b.txt", "b\n", "Second\n")

        bad_invocations = [
            ["-C", str(self.repo), "--author-name", "X"],
            ["-C", str(self.repo), "--author-name", "X", "--all", "-c", c1],
            ["-C", str(self.repo), "--author-name", "X", "-r", f"{c1}...{c2}"],
            ["-C", str(self.repo), "--author-name", "X", "-r", "HEAD..HEAD~1"],
            ["-C", str(self.repo), "-m", "One", "--root", "HEAD"],
            ["-C", str(self.repo), "--replace", "NOMATCH", "Y", "--all"],
            ["-C", str(self.repo), "--regex", "NOMATCH", "Y", "--all"],
            ["-C", str(self.repo), "--author-date", "2024-01-01T00:00:00", "-c", c1],
            ["-C", str(self.repo), "--author-date", "2024-01-01T00:00:00.5Z", "-c", c1],
            ["-C", str(self.repo), "--author-tz", "+2500", "-c", c1],
            ["-C", str(self.repo), "--author-tz", "+1430", "-c", c1],
            ["-C", str(self.repo), "--author-email", "bad-email", "-c", c1],
            ["-C", str(self.repo), "--author-name", "Bad<Name", "-c", c1],
            ["-C", str(self.repo), "--author-name", "Bad\nName", "-c", c1],
        ]
        for args in bad_invocations:
            code, _, _ = self._run_main(args)
            self.assertNotEqual(code, 0, msg=f"Expected failure for {args}")
            self.assertEqual(self._rev_parse(self.repo, "HEAD"), c2)

    def test_unreachable_remote_only_and_tag_only_commits(self) -> None:
        self._commit_file(self.repo, "a.txt", "a\n", "Main\n")
        tree = self._rev_parse(self.repo, "HEAD^{tree}")
        orphan = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                "author A <a@example.com> 1700000000 +0000\n"
                "committer B <b@example.com> 1700000000 +0000\n\nOrphan\n"
            ).encode("ascii"),
        )
        code_orphan, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", orphan]
        )
        self.assertNotEqual(code_orphan, 0)

        remote_only = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                "author A <a@example.com> 1700000001 +0000\n"
                "committer B <b@example.com> 1700000001 +0000\n\nRemote\n"
            ).encode("ascii"),
        )
        self._run_git(
            self.repo, ["update-ref", "refs/remotes/origin/side", remote_only]
        )
        code_remote, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", remote_only]
        )
        self.assertNotEqual(code_remote, 0)

        tag_only = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                "author A <a@example.com> 1700000002 +0000\n"
                "committer B <b@example.com> 1700000002 +0000\n\nTagOnly\n"
            ).encode("ascii"),
        )
        self._run_git(self.repo, ["tag", "v-only", tag_only])
        code_tag, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "X", "-c", tag_only]
        )
        self.assertNotEqual(code_tag, 0)

        # With --rewrite-tags, tag-only commit is reachable and rewritten
        code_tag_ok, _, err_tag = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Tag Rewritten",
                "-c",
                tag_only,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code_tag_ok, 0, msg=err_tag)
        self.assertNotEqual(self._rev_parse(self.repo, "v-only"), tag_only)

    def test_noop_dry_run_c_flag_and_git_edit_subprocess(self) -> None:
        c1 = self._commit_file(
            self.repo,
            "a.txt",
            "a\n",
            "Init\n",
            author_name="Same Name",
        )
        before_objs = self._loose_objects(self.repo)

        # No-op idempotency
        code_noop, out_noop, err_noop = self._run_main(
            ["-C", str(self.repo), "--author-name", "Same Name", "-c", c1]
        )
        self.assertEqual(code_noop, 0, msg=err_noop)
        self.assertIn("No commits changed", out_noop)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), c1)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # --dry-run writes zero loose objects
        code_dry, out_dry, err_dry = self._run_main(
            ["-C", str(self.repo), "--author-name", "Dry Name", "-c", c1, "--dry-run"]
        )
        self.assertEqual(code_dry, 0, msg=err_dry)
        self.assertIn(c1, out_dry)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), c1)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Repeated matching -C works; conflicting -C fails fast
        code_after, _, err_after = self._run_main(
            ["--author-name", "After C", "-C", str(self.repo), "-c", c1]
        )
        self.assertEqual(code_after, 0, msg=err_after)
        c1_after = self._rev_parse(self.repo, "HEAD")
        self.assertNotEqual(c1_after, c1)

        other_dir = self.root / "other"
        other_dir.mkdir()
        code_conflict, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Conflict",
                "-C",
                str(other_dir),
                "-c",
                c1_after,
            ]
        )
        self.assertNotEqual(code_conflict, 0)

        # Direct execution of scripts/git_edit.py
        direct_proc = subprocess.run(
            [
                str(SCRIPT_PATH),
                "-C",
                str(self.repo),
                "--author-name",
                "Direct Script Author",
                "-c",
                c1_after,
            ],
            capture_output=True,
            text=True,
            env=_clean_git_env(),
            check=False,
        )
        self.assertEqual(direct_proc.returncode, 0, msg=direct_proc.stderr)
        after_direct = self._rev_parse(self.repo, "HEAD")
        self.assertIn(
            b"author Direct Script Author ",
            self._cat_file(self.repo, after_direct),
        )

        # Subprocess CLI test invoking `git edit` via temporary PATH symlink
        with tempfile.TemporaryDirectory() as bin_dir:
            symlink_path = Path(bin_dir) / "git-edit"
            symlink_path.symlink_to(SCRIPT_PATH)
            path_val = f"{bin_dir}{os.pathsep}{os.environ.get('PATH', '')}"
            env = _clean_git_env({"PATH": path_val})
            proc = subprocess.run(
                [
                    "git",
                    "-C",
                    str(self.repo),
                    "edit",
                    "--author-name",
                    "Subprocess Author",
                    "-c",
                    after_direct,
                ],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)
        new_head = self._rev_parse(self.repo, "HEAD")
        self.assertIn(b"author Subprocess Author ", self._cat_file(self.repo, new_head))
        self._assert_fsck(self.repo)


class TestPublicParsingAndValidation(unittest.TestCase):
    """Unit tests for exported parsing and validation helpers."""

    def test_validate_person_name_and_email(self) -> None:
        validate_person_name("Alice Example")
        validate_person_email("alice@example.com")
        for bad_name in ("", "  ", " Alice", "Alice ", "A<B", "A>B", "A\nB", "A\x00B"):
            with self.assertRaises(GitEditError):
                validate_person_name(bad_name)
        for bad_email in (
            "",
            "alice",
            "@example.com",
            "alice@",
            "a b@example.com",
            "a@b@example.com",
            "a<b@example.com",
            "a@b\n.com",
        ):
            with self.assertRaises(GitEditError):
                validate_person_email(bad_email)

    def test_parse_identity_timezone_and_timestamp(self) -> None:
        self.assertEqual(
            parse_identity("Alice <alice@example.com>"),
            ("Alice", "alice@example.com"),
        )
        with self.assertRaises(GitEditError):
            parse_identity("Alice <alice@example.com")

        self.assertEqual(parse_timezone_offset("Z"), b"+0000")
        self.assertEqual(parse_timezone_offset("z"), b"+0000")
        self.assertEqual(parse_timezone_offset("-07:00"), b"-0700")
        self.assertEqual(parse_timezone_offset("+1400"), b"+1400")
        for bad_tz in ("+2500", "+1430", "+0060", "UTC", "0500"):
            with self.assertRaises(GitEditError):
                parse_timezone_offset(bad_tz)

        self.assertEqual(
            parse_git_timestamp("2024-01-15T12:30:45Z"),
            (1705321845, b"+0000"),
        )
        self.assertEqual(
            parse_git_timestamp("@1700000000 -05:00"),
            (1700000000, b"-0500"),
        )
        self.assertEqual(
            parse_git_timestamp("9999-12-31T23:59:59-01:00"),
            (253402304399, b"-0100"),
        )
        for bad_ts in (
            "2024-01-15T12:30:45",
            "2024-01-15T12:30:45.123Z",
            "@-1 +0000",
            "0001-01-01T00:00:00+01:00",
        ):
            with self.assertRaises(GitEditError):
                parse_git_timestamp(bad_ts)

    def test_parse_and_serialize_commit_and_tag_roundtrip(self) -> None:
        raw_commit = (
            b"tree "
            + b"a" * 40
            + b"\n"
            + b"parent "
            + b"b" * 40
            + b"\n"
            + b"parent "
            + b"c" * 40
            + b"\n"
            + b"author Ren\xe9 <rene@example.com> 1700000000 +0200\n"
            + b"committer Bob <bob@example.com> 1700000100 -0500\n"
            + b"encoding ISO-8859-1\n"
            + b"gpgsig -----BEGIN PGP SIGNATURE-----\n"
            + b" \n"
            + b" abc\n"
            + b" -----END PGP SIGNATURE-----\n"
            + b"x-custom val\n"
            + b"\n"
            + b"Caf\xe9\n"
        )
        parsed = parse_commit(raw_commit)
        self.assertIsInstance(parsed, RawCommit)
        self.assertEqual(parsed.tree, "a" * 40)
        self.assertEqual(parsed.parents, ("b" * 40, "c" * 40))
        self.assertEqual(parsed.author.name, b"Ren\xe9")
        self.assertEqual(parsed.author.epoch, 1700000000)
        self.assertEqual(parsed.author.tz, b"+0200")
        self.assertEqual(len(parsed.extra_headers), 3)
        self.assertIsInstance(parsed.extra_headers[0], HeaderEntry)
        self.assertEqual(serialize_commit(parsed), raw_commit)

        raw_tag = (
            b"object "
            + b"d" * 40
            + b"\n"
            + b"type commit\n"
            + b"tag v1.0\n"
            + b"tagger Tagger <tagger@example.com> 1700000200 +0000\n"
            + b"\n"
            + b"Release 1.0\n"
        )
        parsed_tag = parse_tag(raw_tag)
        self.assertIsInstance(parsed_tag, RawTag)
        self.assertEqual(parsed_tag.object_oid, "d" * 40)
        self.assertEqual(parsed_tag.object_type, "commit")
        self.assertEqual(parsed_tag.tag, b"v1.0")
        self.assertIsInstance(parsed_tag.tagger, PersonIdent)
        self.assertEqual(serialize_tag(parsed_tag), raw_tag)

        # Tag without tagger roundtrips cleanly too
        tag_no_tagger = b"object " + b"e" * 40 + b"\ntype commit\ntag v0\n\nNo tagger\n"
        parsed_no_tagger = parse_tag(tag_no_tagger)
        self.assertIsNone(parsed_no_tagger.tagger)
        self.assertEqual(serialize_tag(parsed_no_tagger), tag_no_tagger)

        # Malformed objects raise GitEditError
        with self.assertRaises(GitEditError):
            parse_commit(b"not a commit")
        with self.assertRaises(GitEditError):
            parse_tag(b"object " + b"a" * 40 + b"\n\nbad")

        plan = RewritePlan(
            oid_map={"old": "new"},
            rewritten_commits={"new": raw_commit},
            tag_oid_map={},
            rewritten_tags={},
            ref_updates=(
                RefUpdate(
                    refname="refs/heads/main",
                    old_oid="old",
                    new_oid="new",
                    no_deref=False,
                ),
            ),
        )
        self.assertEqual(plan.oid_map["old"], "new")


class TestNotesAndOffBranchTags(GitEditTestCase):
    """Tests off-branch tagged descendants and --rewrite-notes hardening."""

    def _build_tree_from_entries(
        self, repo: Path, entries: list[tuple[str, str, str, str]]
    ) -> str:
        """Creates a nested Git tree from (mode, type, oid, path) tuples."""
        root: dict[str, object] = {}
        for mode, obj_type, oid, rel_path in entries:
            parts = rel_path.split("/")
            node: dict[str, object] = root
            for part in parts[:-1]:
                child = node.get(part)
                if child is None:
                    nxt: dict[str, object] = {}
                    node[part] = nxt
                    node = nxt
                else:
                    assert isinstance(child, dict)
                    node = child
            node[parts[-1]] = (mode, obj_type, oid)

        def _mktree(node: dict[str, object]) -> str:
            lines: list[str] = []
            for name, val in sorted(node.items()):
                if isinstance(val, dict):
                    sub_oid = _mktree(val)
                    lines.append(f"040000 tree {sub_oid}\t{name}")
                else:
                    mode, obj_type, oid = val  # type: ignore[misc]
                    lines.append(f"{mode} {obj_type} {oid}\t{name}")
            payload = ("\n".join(lines) + "\n").encode("utf-8")
            res = self._run_git(repo, ["mktree"], input_bytes=payload)
            return res.stdout.decode("ascii").strip()

        return _mktree(root)

    def _hash_blob(self, repo: Path, content: bytes) -> str:
        res = self._run_git(
            repo,
            ["hash-object", "-t", "blob", "-w", "--stdin"],
            input_bytes=content,
        )
        return res.stdout.decode("ascii").strip()

    def test_off_branch_tagged_descendant_requires_rewrite_tags(self) -> None:
        r_oid = self._commit_file(self.repo, "r.txt", "r\n", "Root\n")
        a_oid = self._commit_file(self.repo, "a.txt", "a\n", "Commit A\n")
        b_oid = self._commit_file(self.repo, "b.txt", "b\n", "Commit B\n")

        self._run_git(self.repo, ["checkout", "-b", "hotfix", a_oid])
        c_oid = self._commit_file(self.repo, "c.txt", "c\n", "Hotfix C\n")
        self._run_git(self.repo, ["tag", "v1.0-light", c_oid])
        self._run_git(self.repo, ["tag", "-a", "v1.0-annot", "-m", "Hotfix tag", c_oid])
        annot_before = self._rev_parse(self.repo, "v1.0-annot")
        self._run_git(self.repo, ["checkout", "main"])
        self._run_git(self.repo, ["branch", "-D", "hotfix"])

        # Off-branch tagged descendant C must block edit of A without --rewrite-tags
        before_objs = self._loose_objects(self.repo)
        code_fail, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Updated A", "-c", a_oid]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)
        self.assertEqual(self._rev_parse(self.repo, "main"), b_oid)
        self.assertEqual(self._rev_parse(self.repo, "v1.0-light"), c_oid)
        self.assertEqual(self._rev_parse(self.repo, "v1.0-annot"), annot_before)

        # With --rewrite-tags, both main and off-branch tags update cleanly
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Updated A",
                "-c",
                a_oid,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        new_a = self._rev_parse(self.repo, "main~1")
        new_c = self._rev_parse(self.repo, "v1.0-light")
        self.assertNotEqual(new_a, a_oid)
        self.assertNotEqual(new_c, c_oid)
        self.assertEqual(self._rev_parse(self.repo, "v1.0-light^1"), new_a)
        self.assertEqual(self._rev_parse(self.repo, "v1.0-annot^{commit}"), new_c)
        self.assertEqual(self._rev_parse(self.repo, "main~2"), r_oid)
        self._assert_fsck(self.repo)

    def test_notes_flat_and_fanout_rewrites_dry_run_and_metadata(self) -> None:
        c0 = self._commit_file(self.repo, "0.txt", "0\n", "Untouched root\n")
        c1 = self._commit_file(self.repo, "1.txt", "1\n", "Target one\n")
        c2 = self._commit_file(self.repo, "2.txt", "2\n", "Target two\n")
        self._run_git(self.repo, ["tag", "-a", "v-noted", "-m", "Noted tag", c2])
        t1 = self._rev_parse(self.repo, "v-noted")

        b_c0 = self._hash_blob(self.repo, b"note for c0\n")
        b_c1 = self._hash_blob(self.repo, b"note for c1\n")
        b_c2 = self._hash_blob(self.repo, b"note for c2\n")
        b_t1 = self._hash_blob(self.repo, b"note for tag\n")
        b_non_note = self._hash_blob(self.repo, b"non-note file\n")
        b_rev = self._hash_blob(self.repo, b"review note\n")

        notes_tree = self._build_tree_from_entries(
            self.repo,
            [
                ("100644", "blob", b_c0, f"{c0[:2]}/{c0[2:]}"),
                ("100644", "blob", b_c1, c1),
                ("100644", "blob", b_c2, f"{c2[:2]}/{c2[2:]}"),
                ("100644", "blob", b_t1, f"{t1[:2]}/{t1[2:4]}/{t1[4:]}"),
                ("100644", "blob", b_non_note, "README.txt"),
            ],
        )
        base_nc = self._hash_commit(
            self.repo,
            (
                f"tree {notes_tree}\n"
                "author Notes Author <notes@example.com> 1700000111 +0200\n"
                "committer Notes Comm <notes.c@example.com> 1700000222 -0500\n"
                "\n"
                "Initial notes\n"
            ).encode(),
        )
        notes_commit = self._hash_commit(
            self.repo,
            (
                f"tree {notes_tree}\n"
                f"parent {base_nc}\n"
                "author Notes Author <notes@example.com> 1700000333 +0200\n"
                "committer Notes Comm <notes.c@example.com> 1700000444 -0500\n"
                "x-notes-custom keep-exact\n"
                "\n"
                "Notes tip\n"
            ).encode(),
        )
        notes_raw_before = self._cat_file(self.repo, notes_commit)
        self._run_git(self.repo, ["update-ref", "refs/notes/commits", notes_commit])

        review_tree = self._build_tree_from_entries(
            self.repo, [("100644", "blob", b_rev, c1)]
        )
        review_commit = self._hash_commit(
            self.repo,
            (
                f"tree {review_tree}\n"
                "author Rev <rev@example.com> 1700000555 +0000\n"
                "committer Rev <rev@example.com> 1700000555 +0000\n"
                "\n"
                "Review notes\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/notes/review", review_commit])

        # Default fails fast when rewritten commit/tag OIDs have notes
        before_objs = self._loose_objects(self.repo)
        code_fail, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Noted Author",
                "-c",
                c1,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # --dry-run with --rewrite-notes writes zero objects
        code_dry, out_dry, err_dry = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Noted Author",
                "-c",
                c1,
                "--rewrite-tags",
                "--rewrite-notes",
                "--dry-run",
            ]
        )
        self.assertEqual(code_dry, 0, msg=err_dry)
        self.assertEqual(self._loose_objects(self.repo), before_objs)
        self.assertIn("refs/notes/commits", out_dry)
        self.assertIn("refs/notes/review", out_dry)

        # Real run rewrites notes, preserves fanout widths & commit metadata
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Noted Author",
                "-c",
                c1,
                "--rewrite-tags",
                "--rewrite-notes",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        new_c2 = self._rev_parse(self.repo, "HEAD")
        new_t1 = self._rev_parse(self.repo, "v-noted")

        self.assertEqual(
            self._run_git(self.repo, ["notes", "show", new_c1]).stdout,
            b"note for c1\n",
        )
        self.assertEqual(
            self._run_git(self.repo, ["notes", "show", new_c2]).stdout,
            b"note for c2\n",
        )
        self.assertEqual(
            self._run_git(self.repo, ["notes", "show", new_t1]).stdout,
            b"note for tag\n",
        )
        self.assertEqual(
            self._run_git(self.repo, ["notes", "show", c0]).stdout,
            b"note for c0\n",
        )
        self.assertEqual(
            self._run_git(self.repo, ["notes", "--ref=review", "show", new_c1]).stdout,
            b"review note\n",
        )

        # Verify fanout path widths and non-note files are preserved in tree
        ls_res = self._run_git(
            self.repo, ["ls-tree", "-r", "--name-only", "refs/notes/commits"]
        )
        paths = set(ls_res.stdout.decode("utf-8").splitlines())
        self.assertEqual(
            paths,
            {
                f"{c0[:2]}/{c0[2:]}",
                new_c1,
                f"{new_c2[:2]}/{new_c2[2:]}",
                f"{new_t1[:2]}/{new_t1[2:4]}/{new_t1[4:]}",
                "README.txt",
            },
        )

        # Verify notes commit metadata preserved byte-for-byte except tree OID
        new_nc_oid = self._rev_parse(self.repo, "refs/notes/commits")
        new_nc_raw = self._cat_file(self.repo, new_nc_oid)
        new_nc_tree = self._rev_parse(self.repo, "refs/notes/commits^{tree}")
        expected_nc = notes_raw_before.replace(
            f"tree {notes_tree}\n".encode("ascii"),
            f"tree {new_nc_tree}\n".encode("ascii"),
            1,
        )
        self.assertEqual(new_nc_raw, expected_nc)
        self._assert_fsck(self.repo)

    def test_signed_notes_commit_and_note_collision(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "branch-b"])
        c_b = self._commit_file(
            self.repo,
            "s.txt",
            "same\n",
            "Same msg\n",
            author_name="Target Name",
            author_email="same@example.com",
            author_date="1700000100 +0000",
            committer_name="Same Comm",
            committer_email="samec@example.com",
            committer_date="1700000100 +0000",
        )
        self._run_git(self.repo, ["checkout", "main"])
        c_a = self._commit_file(
            self.repo,
            "s.txt",
            "same\n",
            "Same msg\n",
            author_name="Old Name",
            author_email="same@example.com",
            author_date="1700000100 +0000",
            committer_name="Same Comm",
            committer_email="samec@example.com",
            committer_date="1700000100 +0000",
        )
        self.assertNotEqual(c_a, c_b)

        # Build a signed notes commit containing different notes for c_a and c_b
        blob_a = self._hash_blob(self.repo, b"note A\n")
        blob_b = self._hash_blob(self.repo, b"note B\n")
        tree_both = self._build_tree_from_entries(
            self.repo,
            [("100644", "blob", blob_a, c_a), ("100644", "blob", blob_b, c_b)],
        )
        signed_nc = self._hash_commit(
            self.repo,
            (
                f"tree {tree_both}\n"
                "author N <n@example.com> 1700000200 +0000\n"
                "committer N <n@example.com> 1700000200 +0000\n"
                "gpgsig -----BEGIN PGP SIGNATURE-----\n"
                " \n"
                " iQIz\n"
                " -----END PGP SIGNATURE-----\n"
                "\n"
                "Signed notes\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/notes/commits", signed_nc])

        # Editing c_a without collision fails on signed notes commit
        before_objs = self._loose_objects(self.repo)
        code_sig, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Unique Name",
                "-c",
                c_a,
                "--rewrite-notes",
            ]
        )
        self.assertNotEqual(code_sig, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Editing c_a -> "Target Name" triggers collision with existing c_b note
        code_coll, _, err_coll = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Target Name",
                "-c",
                c_a,
                "--rewrite-notes",
                "--strip-signatures",
            ]
        )
        self.assertNotEqual(code_coll, 0)
        self.assertIn("collision", err_coll.lower())
        self.assertEqual(self._rev_parse(self.repo, "refs/notes/commits"), signed_nc)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Non-colliding edit with --rewrite-notes --strip-signatures succeeds
        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Unique Name",
                "-c",
                c_a,
                "--rewrite-notes",
                "--strip-signatures",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        new_nc = self._rev_parse(self.repo, "refs/notes/commits")
        self.assertNotIn(b"gpgsig", self._cat_file(self.repo, new_nc))
        self.assertEqual(self._rev_parse(self.repo, "HEAD~1"), base)
        self._assert_fsck(self.repo)


class TestWorktreesSymrefsAndEnv(GitEditTestCase):
    """Tests multi-worktree guards, detached HEADs, $GIT_DIR, and symrefs."""

    def test_linked_worktree_dirty_checks_and_allow_dirty_diff_preservation(
        self,
    ) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        wt1 = self.root / "wt1"
        wt2 = self.root / "wt2"
        self._run_git(self.repo, ["worktree", "add", "-b", "wt-one", str(wt1)])
        self._run_git(self.repo, ["worktree", "add", "-b", "wt-two", str(wt2)])
        self._commit_file(wt1, "w1.txt", "w1\n", "WT1\n")
        self._commit_file(wt2, "w2.txt", "w2\n", "WT2\n")

        # Dirty unstaged change in linked wt1 blocks rewrite from main repo
        (wt1 / "w1.txt").write_text("w1 dirty\n", encoding="utf-8")
        before_objs = self._loose_objects(self.repo)
        code_wt1, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked", "-c", c1]
        )
        self.assertNotEqual(code_wt1, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Dirty staged change in linked wt2 also blocks without --allow-dirty
        (wt2 / "w2_staged.txt").write_text("staged\n", encoding="utf-8")
        self._run_git(wt2, ["add", "w2_staged.txt"])
        (self.repo / "a.txt").write_text("main dirty\n", encoding="utf-8")
        before_objs_wt2 = self._loose_objects(self.repo)

        code_wt2, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked2", "-c", c1]
        )
        self.assertNotEqual(code_wt2, 0)
        self.assertEqual(self._loose_objects(self.repo), before_objs_wt2)

        main_diff_before = self._run_git(self.repo, ["diff"]).stdout
        wt1_diff_before = self._run_git(wt1, ["diff"]).stdout
        wt2_cached_before = self._run_git(wt2, ["diff", "--cached"]).stdout

        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Allowed All Dirty",
                "-c",
                c1,
                "--allow-dirty",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)
        self.assertEqual(self._run_git(self.repo, ["diff"]).stdout, main_diff_before)
        self.assertEqual(self._run_git(wt1, ["diff"]).stdout, wt1_diff_before)
        self.assertEqual(
            self._run_git(wt2, ["diff", "--cached"]).stdout, wt2_cached_before
        )
        self._assert_fsck(self.repo)

    def test_remote_detached_head_in_linked_and_main_worktree(self) -> None:
        c0 = self._commit_file(self.repo, "0.txt", "0\n", "Root\n")
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        subdir = self.repo / "nested" / "dir"
        subdir.mkdir(parents=True)
        (subdir / "f.txt").write_text("sub\n", encoding="utf-8")
        self._run_git(self.repo, ["add", "nested/dir/f.txt"])
        self._run_git(self.repo, ["commit", "-m", "Tip\n"])
        c2 = self._rev_parse(self.repo, "HEAD")

        wt_det = self.root / "wt_det"
        wt_untouched = self.root / "wt_untouched"
        self._run_git(self.repo, ["worktree", "add", "--detach", str(wt_det), c2])
        self._run_git(self.repo, ["worktree", "add", "--detach", str(wt_untouched), c0])

        # Unaffected detached HEAD in wt_untouched does NOT block rewrite of c1
        # Affected detached HEAD in wt_det DOES fail fast with 0 writes
        before_objs = self._loose_objects(self.repo)
        code_fail, _, err_fail = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked Detach", "-c", c1]
        )
        self.assertNotEqual(code_fail, 0)
        self.assertIn("detached head", err_fail.lower())
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Running from inside wt_det with main still on branch 'main' works,
        # updating wt_det's detached HEAD while wt_untouched stays on c0
        code_wt, _, err_wt = self._run_main(
            ["-C", str(wt_det), "--author-name", "Detached Updated", "-c", c1]
        )
        self.assertEqual(code_wt, 0, msg=err_wt)
        new_c2 = self._rev_parse(self.repo, "main")
        self.assertNotEqual(new_c2, c2)
        self.assertEqual(self._rev_parse(wt_det, "HEAD"), new_c2)
        self.assertEqual(self._rev_parse(wt_untouched, "HEAD"), c0)
        det_sym = self._run_git(wt_det, ["symbolic-ref", "-q", "HEAD"], check=False)
        self.assertNotEqual(det_sym.returncode, 0)

        # Detach main repo, put wt_det back onto a branch, and run from a subdir
        # of the detached main worktree
        self._run_git(self.repo, ["checkout", "--detach", new_c2])
        self._run_git(wt_det, ["checkout", "-B", "wt-tmp", new_c2])
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        code_sub, _, err_sub = self._run_main(
            ["-C", str(subdir), "--committer-name", "Subdir Detached", "-c", new_c1]
        )
        self.assertEqual(code_sub, 0, msg=err_sub)
        final_c2 = self._rev_parse(self.repo, "HEAD")
        self.assertNotEqual(final_c2, new_c2)
        self.assertEqual(self._rev_parse(wt_det, "HEAD"), final_c2)
        self.assertEqual(self._rev_parse(wt_untouched, "HEAD"), c0)
        self._assert_fsck(self.repo)

    def test_exported_git_dir_does_not_hijack_explicit_c_flag(self) -> None:
        s1 = self._commit_file(self.repo, "s.txt", "self\n", "Self commit\n")
        other = self.root / "other_repo"
        other.mkdir()
        self._init_repo(other)
        o1 = self._commit_file(other, "o.txt", "other\n", "Other commit\n")

        self_objs_before = self._loose_objects(self.repo)
        hijack_env = {
            "GIT_DIR": str(self._git_dir(self.repo)),
            "GIT_WORK_TREE": str(self.repo),
        }
        code, _, err = self._run_main(
            ["-C", str(other), "--author-name", "Explicit Target", "-c", o1],
            env=hijack_env,
        )
        self.assertEqual(code, 0, msg=err)
        new_o1 = self._rev_parse(other, "HEAD")
        self.assertNotEqual(new_o1, o1)
        self.assertIn(b"author Explicit Target ", self._cat_file(other, new_o1))
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), s1)
        self.assertEqual(self._loose_objects(self.repo), self_objs_before)
        self._assert_fsck(other)
        self._assert_fsck(self.repo)

    def test_symrefs_cycles_non_updatable_and_odd_refnames(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        odd_ref = "refs/heads/quote\"name'odd(1);cafe\u00e9"
        self._run_git(self.repo, ["update-ref", odd_ref, c1])

        # Odd refname updates cleanly via update-ref -z --stdin
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Odd Ref Author", "-c", c1]
        )
        self.assertEqual(code, 0, msg=err)
        new_c1 = self._rev_parse(self.repo, "refs/heads/main")
        self.assertEqual(self._rev_parse(self.repo, odd_ref), new_c1)
        self._assert_fsck(self.repo)

        # Symbolic ref under refs/heads/ fails fast with zero new loose objects
        self._run_git(
            self.repo, ["symbolic-ref", "refs/heads/master", "refs/heads/main"]
        )
        objs_before = self._loose_objects(self.repo)
        code_sym, _, err_sym = self._run_main(
            ["-C", str(self.repo), "--author-name", "Symref Author", "-c", new_c1]
        )
        self.assertNotEqual(code_sym, 0)
        self.assertIn("symbolic ref", err_sym.lower())
        self.assertEqual(self._rev_parse(self.repo, "refs/heads/main"), new_c1)
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._run_git(self.repo, ["symbolic-ref", "-d", "refs/heads/master"])

        # Symbolic ref pointing to non-updatable remote ref fails fast
        self._run_git(self.repo, ["update-ref", "refs/remotes/origin/main", new_c1])
        self._run_git(
            self.repo,
            ["symbolic-ref", "refs/heads/remote-alias", "refs/remotes/origin/main"],
        )
        objs_before = self._loose_objects(self.repo)
        code_remote, _, err_remote = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked Alias", "-c", new_c1]
        )
        self.assertNotEqual(code_remote, 0)
        self.assertIn("symbolic ref", err_remote.lower())
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._run_git(self.repo, ["symbolic-ref", "-d", "refs/heads/remote-alias"])

        # Symbolic tag ref fails fast with zero new loose objects
        self._run_git(
            self.repo, ["symbolic-ref", "refs/tags/alias-tag", "refs/heads/main"]
        )
        code_tag_sym, _, err_tag_sym = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked Tag Sym", "-c", new_c1]
        )
        self.assertNotEqual(code_tag_sym, 0)
        self.assertIn("symbolic ref", err_tag_sym.lower())
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._run_git(self.repo, ["symbolic-ref", "-d", "refs/tags/alias-tag"])
        self._assert_fsck(self.repo)


class TestFsckGpgAndCliHardening(GitEditTestCase):
    """Tests fsck.c invariants, gpg-interface.c, CLI edges, and packed storage."""

    def test_fsck_empty_name_ident_and_bodyless_commit_preserved(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{base}^{{tree}}")
        c_empty_ident = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                f"parent {base}\n"
                "author  <bot@example.com> 0 +0000\n"
                "committer Bob <bob@example.com> 1700000010 +0000\n"
                "\n"
                "Bot commit\n"
            ).encode("ascii"),
        )
        c_bodyless_raw = (
            f"tree {tree}\n"
            f"parent {c_empty_ident}\n"
            "author Alice <alice@example.com> 1700000020 +0000\n"
            "committer Bob <bob@example.com> 1700000020 +0000\n"
        ).encode("ascii")
        c_bodyless = self._hash_commit(self.repo, c_bodyless_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", c_bodyless])

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--committer-name",
                "New Bob",
                "-c",
                c_empty_ident,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_empty = self._rev_parse(self.repo, "HEAD~1")
        new_bodyless = self._rev_parse(self.repo, "HEAD")
        self.assertIn(
            b"author  <bot@example.com> 0 +0000\n",
            self._cat_file(self.repo, new_empty),
        )
        expected_bodyless = c_bodyless_raw.replace(
            f"parent {c_empty_ident}\n".encode("ascii"),
            f"parent {new_empty}\n".encode("ascii"),
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_bodyless), expected_bodyless)
        self._assert_fsck(self.repo)

        # Unit-level roundtrip of no-space ident and extra timestamp spacing
        nospace_commit = (
            f"tree {'a' * 40}\n"
            "author <bot@example.com>  0  +0000\n"
            "committer Bob <bob@example.com> 1 +0000\n"
        ).encode("ascii")
        parsed = parse_commit(nospace_commit)
        self.assertFalse(parsed.author.has_space_before_email)
        self.assertFalse(parsed.has_body_separator)
        self.assertEqual(serialize_commit(parsed), nospace_commit)

    def test_fsck_rejects_nul_ascii_incompatible_encoding_and_epoch_overflow(
        self,
    ) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        nul_file = self.root / "nul.txt"
        nul_file.write_bytes(b"bad\x00msg\n")

        for bad_args in (
            ["-C", str(self.repo), "-m", "bad\x00msg", "-c", c1],
            ["-C", str(self.repo), "-F", str(nul_file), "-c", c1],
            ["-C", str(self.repo), "--replace", "Base", "x\x00y", "-c", c1],
            ["-C", str(self.repo), "--regex", "Base", "x\x00y", "-c", c1],
            [
                "-C",
                str(self.repo),
                "--author-date",
                "@9223372036854775808 +0000",
                "-c",
                c1,
            ],
        ):
            code, _, _ = self._run_main(bad_args)
            self.assertNotEqual(code, 0, msg=f"Should reject {bad_args}")

        with self.assertRaises(GitEditError):
            parse_git_timestamp("@9223372036854775808 +0000")
        with self.assertRaises(GitEditError):
            parse_commit(
                (
                    f"tree {'a' * 40}\n"
                    "author A <a@example.com> 9223372036854775808 +0000\n"
                    "committer B <b@example.com> 0 +0000\n\nmsg\n"
                ).encode("ascii")
            )
        with self.assertRaises(GitEditError):
            parse_commit(
                (
                    f"tree {'a' * 40}\n"
                    "author A <a@example.com> 0 +0000\n"
                    "committer B <b@example.com> 0 +0000\n\nmsg\x00\n"
                ).encode("ascii")
            )

        huge_digits = "9" * 5000
        with self.assertRaises(GitEditError):
            parse_git_timestamp(f"{huge_digits} +0000")
        with self.assertRaises(GitEditError):
            parse_git_timestamp(f"{'0' * 5000} +0000")
        with self.assertRaises(GitEditError):
            parse_commit(
                (
                    f"tree {'a' * 40}\n"
                    f"author A <a@example.com> {huge_digits} +0000\n"
                    "committer B <b@example.com> 0 +0000\n\nmsg\n"
                ).encode("ascii")
            )
        code_huge, _, err_huge = self._run_main(
            ["-C", str(self.repo), "--author-date", f"{huge_digits} +0000", "-c", c1]
        )
        self.assertEqual(code_huge, 1)
        self.assertIn("Error:", err_huge)

        # Reject ASCII-incompatible, non-identity, and pseudo-codecs
        tree = self._rev_parse(self.repo, f"{c1}^{{tree}}")
        for bad_enc in (
            "UTF-16",
            "UTF-16LE",
            "UTF-32",
            "UTF-7",
            "utf-8-sig",
            "cp037",
            "cp500",
            "cp864",
            "idna",
            "punycode",
            "undefined",
            "raw_unicode_escape",
            "hz",
            "iso2022_jp",
            "iso2022_jp_2",
            "iso2022_kr",
            "shift_jis_2004",
            "rot_13",
        ):
            enc_oid = self._hash_commit(
                self.repo,
                (
                    f"tree {tree}\n"
                    f"parent {c1}\n"
                    "author A <a@example.com> 1700000100 +0000\n"
                    "committer B <b@example.com> 1700000100 +0000\n"
                    f"encoding {bad_enc}\n"
                    "\n"
                    "Message\n"
                ).encode("ascii"),
            )
            self._run_git(self.repo, ["update-ref", "refs/heads/main", enc_oid])
            code_enc, _, _ = self._run_main(
                ["-C", str(self.repo), "--author-name", "New A", "-c", enc_oid]
            )
            self.assertNotEqual(code_enc, 0, msg=f"Should reject {bad_enc}")

        for good_enc in ("cp1252", "shift_jis", "gb18030"):
            enc_oid = self._hash_commit(
                self.repo,
                (
                    f"tree {tree}\n"
                    f"parent {c1}\n"
                    "author A <a@example.com> 1700000100 +0000\n"
                    "committer B <b@example.com> 1700000100 +0000\n"
                    f"encoding {good_enc}\n"
                    "\n"
                    "Message\n"
                ).encode("ascii"),
            )
            self._run_git(self.repo, ["update-ref", "refs/heads/main", enc_oid])
            code_ok, _, err_ok = self._run_main(
                ["-C", str(self.repo), "--author-name", "New A", "-c", enc_oid]
            )
            self.assertEqual(code_ok, 0, msg=f"Should accept {good_enc}: {err_ok}")

    def test_gpg_tag_armor_prose_quoting_and_chained_mergetag(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        self._run_git(self.repo, ["checkout", "-b", "side"])
        side = self._commit_file(self.repo, "s.txt", "s\n", "Side\n")

        # Tag with BEGIN PGP MESSAGE armor
        pgp_msg_tag = self._hash_tag(
            self.repo,
            (
                f"object {side}\n"
                "type commit\n"
                "tag v-pgp-msg\n"
                "tagger T <t@example.com> 1700000200 +0000\n"
                "\n"
                "Signed with PGP MESSAGE\n"
                "-----BEGIN PGP MESSAGE-----\n"
                "owGbwMvMw\n"
                "-----END PGP MESSAGE-----\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/tags/v-pgp-msg", pgp_msg_tag])

        # Tag quoting PGP signature in prose before real trailing signature
        prose_tag = self._hash_tag(
            self.repo,
            (
                f"object {side}\n"
                "type commit\n"
                "tag v-prose-sig\n"
                "tagger T <t@example.com> 1700000201 +0000\n"
                "\n"
                "Prose quoting header:\n"
                "-----BEGIN PGP SIGNATURE-----\n"
                "quoted example only\n"
                "\n"
                "-----BEGIN PGP SIGNATURE-----\n"
                "iQIzREAL\n"
                "-----END PGP SIGNATURE-----\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/tags/v-prose-sig", prose_tag])

        # Fails without --rewrite-tags or --strip-signatures before nested mergetag
        self._run_git(self.repo, ["checkout", "main"])
        self._commit_file(self.repo, "m.txt", "m\n", "Main\n")

        code_no_tags, _, _ = self._run_main(
            ["-C", str(self.repo), "--author-name", "Base New", "-c", base]
        )
        self.assertNotEqual(code_no_tags, 0)
        code_no_strip, _, _ = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base New",
                "-c",
                base,
                "--rewrite-tags",
            ]
        )
        self.assertNotEqual(code_no_strip, 0)

        code_ok, _, err_ok = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base New",
                "-c",
                base,
                "--rewrite-tags",
                "--strip-signatures",
            ]
        )
        self.assertEqual(code_ok, 0, msg=err_ok)

        msg_tag_raw = self._cat_file(
            self.repo, self._rev_parse(self.repo, "v-pgp-msg"), "tag"
        )
        self.assertNotIn(b"-----BEGIN PGP MESSAGE-----", msg_tag_raw)

        prose_raw = self._cat_file(
            self.repo, self._rev_parse(self.repo, "v-prose-sig"), "tag"
        )
        self.assertIn(
            b"Prose quoting header:\n-----BEGIN PGP SIGNATURE-----",
            prose_raw,
        )
        self.assertIn(b"quoted example only\n", prose_raw)
        self.assertNotIn(b"iQIzREAL", prose_raw)
        self._assert_fsck(self.repo)

        # Nested mergetag (object_type == "tag") referencing an affected commit
        # fails fast even with --rewrite-tags --strip-signatures
        rewritten_base = self._rev_parse(self.repo, "main~1")
        rewritten_side = self._rev_parse(self.repo, "side")
        inner_tag_oid = self._hash_tag(
            self.repo,
            (
                f"object {rewritten_side}\n"
                "type commit\n"
                "tag v-inner\n"
                "tagger T <t@example.com> 1700000202 +0000\n"
                "\n"
                "Inner tag\n"
            ).encode(),
        )
        outer_tag_raw = (
            f"object {inner_tag_oid}\n"
            "type tag\n"
            "tag v-outer\n"
            "tagger T <t@example.com> 1700000203 +0000\n"
            "\n"
            "Outer mergetag\n"
            "-----BEGIN PGP SIGNATURE-----\n"
            "iQIzOUTER\n"
            "-----END PGP SIGNATURE-----\n"
        )
        cur_main = self._rev_parse(self.repo, "main")
        tree = self._rev_parse(self.repo, f"{cur_main}^{{tree}}")
        indented = "\n ".join(outer_tag_raw.rstrip("\n").splitlines())
        merge_oid = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                f"parent {cur_main}\n"
                f"parent {rewritten_side}\n"
                "author A <a@example.com> 1700000300 +0000\n"
                "committer B <b@example.com> 1700000300 +0000\n"
                f"mergetag {indented}\n"
                "\n"
                "Merge nested mergetag\n"
            ).encode(),
        )
        self._run_git(self.repo, ["update-ref", "refs/heads/main", merge_oid])

        objs_before = self._loose_objects(self.repo)
        code_nested, _, err_nested = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Base Nested Blocked",
                "-c",
                rewritten_base,
                "--rewrite-tags",
                "--strip-signatures",
            ]
        )
        self.assertNotEqual(code_nested, 0)
        self.assertIn("nested", err_nested.lower())
        self.assertEqual(self._rev_parse(self.repo, "main"), merge_oid)
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._assert_fsck(self.repo)

    def test_cli_option_like_values_negative_tz_and_typo_exit_code_2(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Has -old text\n")

        # Negative tz (with and without colon) without '--'
        code_tz, _, err_tz = self._run_main(
            ["-C", str(self.repo), "--author-tz", "-0800", "-c", c1]
        )
        self.assertEqual(code_tz, 0, msg=err_tz)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertIn(b" -0800\n", self._cat_file(self.repo, c1))

        code_tz_colon, _, err_tz_colon = self._run_main(
            ["-C", str(self.repo), "--author-tz", "-07:30", "-c", c1]
        )
        self.assertEqual(code_tz_colon, 0, msg=err_tz_colon)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertIn(b" -0730\n", self._cat_file(self.repo, c1))

        # --replace and --regex with option-like pattern and replacement
        code_rep, _, err_rep = self._run_main(
            [
                "-C",
                str(self.repo),
                "--replace",
                "-old",
                "--new",
                "-c",
                c1,
            ]
        )
        self.assertEqual(code_rep, 0, msg=err_rep)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(self._cat_file(self.repo, c1).endswith(b"\n\nHas --new text\n"))

        code_rep2, _, err_rep2 = self._run_main(
            ["-C", str(self.repo), "--replace", "--new", "-c", "-c", c1]
        )
        self.assertEqual(code_rep2, 0, msg=err_rep2)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(self._cat_file(self.repo, c1).endswith(b"\n\nHas -c text\n"))

        code_reg, _, err_reg = self._run_main(
            ["-C", str(self.repo), "--regex", "-c", "-new", "-c", c1]
        )
        self.assertEqual(code_reg, 0, msg=err_reg)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(self._cat_file(self.repo, c1).endswith(b"\n\nHas -new text\n"))

        # '=' syntax for leading-dash author-name and message values
        code_pos, _, err_pos = self._run_main(
            ["-C", str(self.repo), "--author-name=--dash-author", "-c", c1]
        )
        self.assertEqual(code_pos, 0, msg=err_pos)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertIn(b"author --dash-author ", self._cat_file(self.repo, c1))

        code_msg, _, err_msg = self._run_main(
            ["-C", str(self.repo), "-m=--wip--", "-c", c1]
        )
        self.assertEqual(code_msg, 0, msg=err_msg)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(self._cat_file(self.repo, c1).endswith(b"\n\n--wip--\n"))

        code_msg2, _, err_msg2 = self._run_main(
            ["-C", str(self.repo), "--message=--dry-run", "-c", c1]
        )
        self.assertEqual(code_msg2, 0, msg=err_msg2)
        c1 = self._rev_parse(self.repo, "HEAD")
        self.assertTrue(self._cat_file(self.repo, c1).endswith(b"\n\n--dry-run\n"))

        # Unknown, abbreviated, duplicate, and mutually-exclusive flags fail code 2
        for bad_cli in (
            ["-C", str(self.repo), "--author-name", "X", "-c", c1, "--typo"],
            ["-C", str(self.repo), "--author-name", "-foo", "-c", c1],
            ["-C", str(self.repo), "-m", "hi", "--typo", "-c", c1],
            ["-C", str(self.repo), "-m", "--dry-rn", "-c", c1],
            ["-C", str(self.repo), "--replace", "-old"],
            ["-C", str(self.repo), "--author-name", "X", "-c", c1, "--allow"],
            [
                "-C",
                str(self.repo),
                "--author-name",
                "A",
                "--author-name",
                "B",
                "-c",
                c1,
            ],
            ["-C", str(self.repo), "-m", "a", "-m", "b", "-c", c1],
            [
                "-C",
                str(self.repo),
                "--replace",
                "a",
                "b",
                "--replace",
                "c",
                "d",
                "-c",
                c1,
            ],
            ["-C", str(self.repo), "-m", "a", "-e", "-c", c1],
        ):
            with self.assertRaises(SystemExit) as ctx:
                self._run_main(bad_cli)
            self.assertEqual(ctx.exception.code, 2)
            self.assertEqual(self._rev_parse(self.repo, "HEAD"), c1)

        self._assert_fsck(self.repo)

    def test_packed_refs_commit_graph_and_submodule_preservation(self) -> None:
        files_repo = self.root / "files_packed"
        files_repo.mkdir()
        self._init_repo(files_repo, ref_format="files")

        sub_repo = self.root / "sub_repo"
        sub_repo.mkdir()
        self._init_repo(sub_repo)
        self._commit_file(sub_repo, "sub.txt", "sub\n", "Sub init\n")

        c1 = self._commit_file(files_repo, "a.txt", "a\n", "Main init\n")
        self._run_git(
            files_repo,
            [
                "-c",
                "protocol.file.allow=always",
                "submodule",
                "add",
                str(sub_repo),
                "submod",
            ],
        )
        self._run_git(files_repo, ["commit", "-m", "Add submodule"])
        c2 = self._rev_parse(files_repo, "HEAD")
        self.assertTrue((files_repo / "submod" / ".git").is_file())

        self._run_git(files_repo, ["branch", "release", c2])
        self._run_git(files_repo, ["tag", "v-packed", c2])
        self._run_git(files_repo, ["pack-refs", "--all"])
        self._run_git(files_repo, ["commit-graph", "write", "--reachable"])
        self.assertTrue((self._git_dir(files_repo) / "packed-refs").is_file())

        code, _, err = self._run_main(
            [
                "-C",
                str(files_repo),
                "--author-name",
                "Packed Submod Author",
                "-c",
                c1,
                "--rewrite-tags",
            ]
        )
        self.assertEqual(code, 0, msg=err)
        new_c2 = self._rev_parse(files_repo, "main")
        self.assertNotEqual(new_c2, c2)
        self.assertEqual(self._rev_parse(files_repo, "release"), new_c2)
        self.assertEqual(self._rev_parse(files_repo, "v-packed"), new_c2)
        self.assertTrue((files_repo / "submod" / ".git").is_file())
        self.assertEqual(
            (files_repo / "submod" / "sub.txt").read_text(encoding="utf-8"),
            "sub\n",
        )
        self._assert_fsck(files_repo)


class TestMultiMetadataCombos(GitEditTestCase):
    """Covers simultaneous multi-field metadata edits in one atomic pass."""

    def test_author_committer_and_message_combo_preserves_untouched_bytes(
        self,
    ) -> None:
        c1 = self._commit_file(
            self.repo,
            "a.txt",
            "one\n",
            "Original subject\n",
            author_name="Orig Author",
            author_email="orig.author@example.com",
            author_date="1700000000 +0200",
            committer_name="Orig Committer",
            committer_email="orig.comm@example.com",
            committer_date="1700000050 -0500",
        )
        c2 = self._commit_file(self.repo, "b.txt", "two\n", "Child commit\n")
        c1_raw = self._cat_file(self.repo, c1)
        c2_raw = self._cat_file(self.repo, c2)

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author",
                "Alice <alice@example.org>",
                "--author-date",
                "2024-05-01T10:00:00-04:00",
                "--committer-name",
                "Merge Bot",
                "--committer-tz",
                "+0900",
                "-m",
                "Unified subject",
                "-c",
                c1,
            ]
        )
        self.assertEqual(code, 0, msg=err)

        new_c2 = self._rev_parse(self.repo, "HEAD")
        new_c1 = self._rev_parse(self.repo, "HEAD~1")
        expected_c1 = (
            c1_raw.replace(
                b"author Orig Author <orig.author@example.com> 1700000000 +0200\n",
                b"author Alice <alice@example.org> 1714572000 -0400\n",
                1,
            )
            .replace(
                b"committer Orig Committer <orig.comm@example.com> 1700000050 -0500\n",
                b"committer Merge Bot <orig.comm@example.com> 1700000050 +0900\n",
                1,
            )
            .replace(b"\n\nOriginal subject\n", b"\n\nUnified subject\n", 1)
        )
        self.assertEqual(self._cat_file(self.repo, new_c1), expected_c1)
        expected_c2 = c2_raw.replace(
            f"parent {c1}\n".encode("ascii"),
            f"parent {new_c1}\n".encode("ascii"),
            1,
        )
        self.assertEqual(self._cat_file(self.repo, new_c2), expected_c2)
        reflog = self._run_git(
            self.repo, ["reflog", "show", "-n", "1", "refs/heads/main"]
        ).stdout.decode("utf-8", errors="replace")
        self.assertIn("git-edit (", reflog)
        self._assert_fsck(self.repo)

    def test_split_name_email_combo_and_empty_name_ident_handling(
        self,
    ) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{base}^{{tree}}")
        bot_raw = (
            f"tree {tree}\n"
            f"parent {base}\n"
            "author  <bot@example.com> 0 +0000\n"
            "committer Old Comm <old.comm@example.com> 100 +0000\n"
            "\n"
            "Bot commit\n"
        ).encode("ascii")
        bot_oid = self._hash_commit(self.repo, bot_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", bot_oid])

        # Editing email + tz without name preserves empty name and space
        code1, _, err1 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "bot2@example.com",
                "--author-tz",
                "-0700",
                "--committer-name",
                "New Comm",
                "--committer-email",
                "new.comm@example.com",
                "-c",
                bot_oid,
            ]
        )
        self.assertEqual(code1, 0, msg=err1)
        mid_oid = self._rev_parse(self.repo, "HEAD")
        mid_raw = self._cat_file(self.repo, mid_oid)
        self.assertIn(b"author  <bot2@example.com> 0 -0700\n", mid_raw)
        self.assertIn(b"committer New Comm <new.comm@example.com> 100 +0000\n", mid_raw)

        # Adding non-empty author-name + tz updates both cleanly
        code2, _, err2 = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Named Bot",
                "--author-tz",
                "+0100",
                "-c",
                mid_oid,
            ]
        )
        self.assertEqual(code2, 0, msg=err2)
        final_oid = self._rev_parse(self.repo, "HEAD")
        self.assertIn(
            b"author Named Bot <bot2@example.com> 0 +0100\n",
            self._cat_file(self.repo, final_oid),
        )
        self._assert_fsck(self.repo)

    def test_range_combo_partial_replace_and_zero_match_rollback(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "WIP: first\n")
        self._commit_file(self.repo, "b.txt", "b\n", "Keep middle\n")
        c3 = self._commit_file(self.repo, "c.txt", "c\n", "WIP: third\n")

        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "team@example.org",
                "--committer-tz",
                "-0800",
                "--replace",
                "WIP:",
                "feat:",
                "--root",
                c3,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        n3 = self._rev_parse(self.repo, "HEAD")
        n2 = self._rev_parse(self.repo, "HEAD~1")
        n1 = self._rev_parse(self.repo, "HEAD~2")
        self.assertNotEqual(n1, c1)
        for oid, expected_suffix in (
            (n1, b"\n\nfeat: first\n"),
            (n2, b"\n\nKeep middle\n"),
            (n3, b"\n\nfeat: third\n"),
        ):
            raw = self._cat_file(self.repo, oid)
            self.assertIn(b"<team@example.org> 1700000000 +0000\n", raw)
            self.assertIn(b"<bob@example.com> 1700000100 -0800\n", raw)
            self.assertTrue(raw.endswith(expected_suffix))

        # Zero --replace matches in a combo fails fast cleanly without partial write
        objs_before = self._loose_objects(self.repo)
        code_zero, _, err_zero = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Never Written",
                "--replace",
                "DOES_NOT_EXIST",
                "X",
                "--root",
                "HEAD",
            ]
        )
        self.assertNotEqual(code_zero, 0)
        self.assertIn("zero target commits", err_zero.lower())
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), n3)
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._assert_fsck(self.repo)

    def test_interactive_editor_combo_and_pre_editor_encoding_guard(self) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Initial\n")
        ok_editor = self._make_editor_script(
            "combo_editor.py",
            (
                "import sys\n"
                "from pathlib import Path\n"
                "Path(sys.argv[1]).write_text('Editor combo msg\\n', "
                "encoding='utf-8')\n"
            ),
        )
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author",
                "Editor User <ed@example.org>",
                "--committer-tz",
                "+0200",
                "-e",
                "-c",
                base,
            ],
            env={"GIT_EDITOR": str(ok_editor)},
        )
        self.assertEqual(code, 0, msg=err)
        new_base = self._rev_parse(self.repo, "HEAD")
        raw = self._cat_file(self.repo, new_base)
        self.assertIn(b"author Editor User <ed@example.org> 1700000000 +0000\n", raw)
        self.assertIn(
            b"committer Bob Example <bob@example.com> 1700000100 +0200\n",
            raw,
        )
        self.assertTrue(raw.endswith(b"\n\nEditor combo msg\n"))

        # Unencodable --author-name on ISO-8859-1 commit aborts before GIT_EDITOR
        tree = self._rev_parse(self.repo, f"{new_base}^{{tree}}")
        latin1_oid = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\n"
                f"parent {new_base}\n"
                "author Ren\xe9 <rene@example.com> 1700000200 +0000\n"
                "committer Bob Example <bob@example.com> 1700000200 +0000\n"
                "encoding ISO-8859-1\n"
                "\n"
                "Caf\xe9\n"
            ).encode("latin-1"),
        )
        self._run_git(self.repo, ["update-ref", "refs/heads/main", latin1_oid])

        sentinel = self.root / "editor_invoked.flag"
        sentinel_editor = self._make_editor_script(
            "sentinel_editor.py",
            (
                "import sys\n"
                "from pathlib import Path\n"
                f"Path({str(sentinel)!r}).write_text('ran', encoding='utf-8')\n"
            ),
        )
        code_bad, _, err_bad = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-name",
                "Snow \u2603",
                "-e",
                "-c",
                latin1_oid,
            ],
            env={"GIT_EDITOR": str(sentinel_editor)},
        )
        self.assertNotEqual(code_bad, 0)
        self.assertIn("iso-8859-1", err_bad.lower())
        self.assertFalse(sentinel.exists())
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), latin1_oid)
        self._assert_fsck(self.repo)

    def test_partial_noop_preserves_raw_ident_and_full_noop_skips_write(
        self,
    ) -> None:
        base = self._commit_file(self.repo, "a.txt", "a\n", "Base\n")
        tree = self._rev_parse(self.repo, f"{base}^{{tree}}")
        odd_raw = (
            f"tree {tree}\n"
            f"parent {base}\n"
            "author Alice  <a@example.com> 1700000000 +0000\n"
            "committer Bob <b@example.com> 1700000000 +0000\n"
            "\n"
            "Odd ident\n"
        ).encode("ascii")
        odd_oid = self._hash_commit(self.repo, odd_raw)
        self._run_git(self.repo, ["update-ref", "refs/heads/main", odd_oid])

        # No-op --author-email leaves raw author spacing intact while editing committer
        code, _, err = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "a@example.com",
                "--committer-name",
                "Updated",
                "-c",
                odd_oid,
            ]
        )
        self.assertEqual(code, 0, msg=err)
        updated_oid = self._rev_parse(self.repo, "HEAD")
        updated_raw = self._cat_file(self.repo, updated_oid)
        self.assertIn(b"author Alice  <a@example.com> 1700000000 +0000\n", updated_raw)
        self.assertIn(
            b"committer Updated <b@example.com> 1700000000 +0000\n",
            updated_raw,
        )

        # Repeating the exact same combo is a full no-op writing zero objects
        objs_before = self._loose_objects(self.repo)
        code_noop, out_noop, err_noop = self._run_main(
            [
                "-C",
                str(self.repo),
                "--author-email",
                "a@example.com",
                "--committer-name",
                "Updated",
                "-c",
                updated_oid,
            ]
        )
        self.assertEqual(code_noop, 0, msg=err_noop)
        self.assertIn("No commits changed", out_noop)
        self.assertEqual(self._rev_parse(self.repo, "HEAD"), updated_oid)
        self.assertEqual(self._loose_objects(self.repo), objs_before)
        self._assert_fsck(self.repo)

    def test_conflicting_and_missing_metadata_flags_rejected(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "First\n")
        c2 = self._commit_file(self.repo, "b.txt", "b\n", "Second\n")
        objs_before = self._loose_objects(self.repo)

        bad_combos = [
            ["-C", str(self.repo), "-c", c1],
            [
                "-C",
                str(self.repo),
                "--author",
                "A <a@example.com>",
                "--author-name",
                "B",
                "-c",
                c1,
            ],
            [
                "-C",
                str(self.repo),
                "--author",
                "A <a@example.com>",
                "--author-email",
                "b@example.com",
                "-c",
                c1,
            ],
            [
                "-C",
                str(self.repo),
                "--author-date",
                "2024-01-01T00:00:00Z",
                "--author-tz",
                "+0100",
                "-c",
                c1,
            ],
            [
                "-C",
                str(self.repo),
                "--committer",
                "A <a@example.com>",
                "--committer-name",
                "B",
                "-c",
                c1,
            ],
            [
                "-C",
                str(self.repo),
                "--committer",
                "A <a@example.com>",
                "--committer-email",
                "b@example.com",
                "-c",
                c1,
            ],
            [
                "-C",
                str(self.repo),
                "--committer-date",
                "2024-01-01T00:00:00Z",
                "--committer-tz",
                "+0100",
                "-c",
                c1,
            ],
            ["-C", str(self.repo), "--author-name", "X", "-m", "Single", "--all"],
        ]
        for args in bad_combos:
            code, _, _ = self._run_main(args)
            self.assertNotEqual(code, 0, msg=f"Should reject combo: {args}")
            self.assertEqual(self._rev_parse(self.repo, "HEAD"), c2)
            self.assertEqual(self._loose_objects(self.repo), objs_before)

    def test_custom_symbolic_head_rejected(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Init\n")
        self._run_git(self.repo, ["update-ref", "refs/custom/current", c1])
        self._run_git(self.repo, ["symbolic-ref", "HEAD", "refs/custom/current"])
        before_objs = self._loose_objects(self.repo)
        code, _, err = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked", "-c", "HEAD"]
        )
        self.assertEqual(code, 1)
        self.assertIn("refs/custom/current", err)
        self.assertEqual(self._rev_parse(self.repo, "main"), c1)
        self.assertEqual(self._rev_parse(self.repo, "refs/custom/current"), c1)
        self.assertEqual(self._loose_objects(self.repo), before_objs)

        # Restore main HEAD and verify linked worktree with custom HEAD is rejected too
        self._run_git(self.repo, ["symbolic-ref", "HEAD", "refs/heads/main"])
        wt = self.root / "wt_custom"
        self._run_git(self.repo, ["worktree", "add", "--detach", str(wt), c1])
        self._run_git(wt, ["symbolic-ref", "HEAD", "refs/custom/current"])
        code_wt, _, err_wt = self._run_main(
            ["-C", str(self.repo), "--author-name", "Blocked", "-c", c1]
        )
        self.assertEqual(code_wt, 1)
        self.assertIn("refs/custom/current", err_wt)

    def test_editor_window_mutations_abort_without_writes(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "Init\n")
        git_dir = self._git_dir(self.repo)

        scenarios = [
            (
                "late_branch",
                f"subprocess.run(['git', '-C', {str(self.repo)!r}, 'branch', 'late', 'HEAD'], check=True)\n",
                lambda: self._run_git(self.repo, ["branch", "-D", "late"]),
            ),
            (
                "custom_head",
                (
                    f"subprocess.run(['git', '-C', {str(self.repo)!r}, 'update-ref', 'refs/custom/ed', 'HEAD'], check=True)\n"
                    f"subprocess.run(['git', '-C', {str(self.repo)!r}, 'symbolic-ref', 'HEAD', 'refs/custom/ed'], check=True)\n"
                ),
                lambda: (
                    self._run_git(
                        self.repo, ["symbolic-ref", "HEAD", "refs/heads/main"]
                    ),
                    self._run_git(self.repo, ["update-ref", "-d", "refs/custom/ed"]),
                ),
            ),
            (
                "merge_head",
                f"Path({str(git_dir / 'MERGE_HEAD')!r}).write_text({(c1 + chr(10))!r})\n",
                lambda: (git_dir / "MERGE_HEAD").unlink(),
            ),
            (
                "dirty_tracked",
                f"Path({str(self.repo / 'a.txt')!r}).write_text('dirty\\n')\n",
                lambda: (self.repo / "a.txt").write_text("a\n"),
            ),
        ]
        for label, mutation, cleanup in scenarios:
            editor = self._make_editor_script(
                f"ed_{label}.py",
                (
                    "import subprocess, sys\n"
                    "from pathlib import Path\n"
                    f"{mutation}"
                    "Path(sys.argv[1]).write_text('Edited\\n', encoding='utf-8')\n"
                ),
            )
            before_objs = self._loose_objects(self.repo)
            try:
                code, _, _ = self._run_main(
                    ["-C", str(self.repo), "-e", "-c", c1],
                    env={"GIT_EDITOR": str(editor)},
                )
                self.assertEqual(code, 1, msg=f"Scenario {label} should abort")
                self.assertEqual(self._rev_parse(self.repo, "refs/heads/main"), c1)
                self.assertEqual(self._loose_objects(self.repo), before_objs)
            finally:
                cleanup()

    def test_batched_hash_object_writes_once_per_object_type(self) -> None:
        c1 = self._commit_file(self.repo, "a.txt", "a\n", "One\n")
        c2 = self._commit_file(self.repo, "b.txt", "b\n", "Two\n")
        tree = self._rev_parse(self.repo, f"{c2}^{{tree}}")
        bodyless = self._hash_commit(
            self.repo,
            (
                f"tree {tree}\nparent {c2}\n"
                "author A <a@example.com> 1700000200 +0000\n"
                "committer B <b@example.com> 1700000200 +0000\n"
            ).encode("ascii"),
        )
        self._run_git(self.repo, ["update-ref", "refs/heads/main", bodyless])
        self._run_git(self.repo, ["tag", "-a", "v-batch", "-m", "Tag", bodyless])
        self._run_git(self.repo, ["notes", "add", "-m", "note", c1])

        weird_tmp = self.root / 'weird "tmp" dir'
        weird_tmp.mkdir()
        real_run = subprocess.run
        hash_calls: list[list[str]] = []

        def spy_run(cmd: object, *args: object, **kwargs: object) -> object:
            if isinstance(cmd, list) and "hash-object" in cmd:
                hash_calls.append(cmd)
            return real_run(cmd, *args, **kwargs)  # type: ignore[call-overload]

        with (
            patch("scripts.git_edit.subprocess.run", side_effect=spy_run),
            patch("tempfile.tempdir", None),
        ):
            code, _, err = self._run_main(
                [
                    "-C",
                    str(self.repo),
                    "--author-name",
                    "Batched Author",
                    "-c",
                    c1,
                    "--rewrite-tags",
                    "--rewrite-notes",
                ],
                env={"TMPDIR": str(weird_tmp)},
            )
        self.assertEqual(code, 0, msg=err)
        self.assertEqual(len(hash_calls), 3)
        self.assertTrue(
            all(any(str(weird_tmp) in arg for arg in cmd) for cmd in hash_calls)
        )
        self._assert_fsck(self.repo)
