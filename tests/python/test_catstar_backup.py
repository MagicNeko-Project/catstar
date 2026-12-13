"""Unit tests for src/bin/catstar-backup.sh."""

import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent.parent
BACKUP_SCRIPT = REPO_ROOT / "src" / "bin" / "catstar-backup.sh"


class TestCatstarBackupScript(unittest.TestCase):
    def setUp(self):
        self.assertTrue(
            BACKUP_SCRIPT.exists(), f"Backup script not found at {BACKUP_SCRIPT}"
        )

    def run_backup_script(self, env_override: dict, unset_keys: tuple[str, ...] = ()):
        env = os.environ.copy()
        for key in unset_keys:
            env.pop(key, None)
        env.update(env_override)
        result = subprocess.run(
            ["bash", str(BACKUP_SCRIPT)],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        return result

    @staticmethod
    def _write_executable(directory: Path, name: str, content: str) -> Path:
        path = directory / name
        path.write_text(content, encoding="utf-8")
        path.chmod(path.stat().st_mode | stat.S_IXUSR)
        return path

    def test_backup_success_logs_preserved(self):
        env = {
            "BACKUP_TEST": "0",
            "NOTIFY_SEND_SUMMARY": "1",
            "NOTIFY_DEBUG": "1",
            "MACHINE_NAME": "TestHost",
        }
        res = self.run_backup_script(env)
        self.assertEqual(
            res.returncode, 0, f"Script failed with output:\n{res.stdout}\n{res.stderr}"
        )
        self.assertIn("TestHost 备份完成✅", res.stdout)
        self.assertIn("Catstar - 喵星备份日志", res.stdout)
        self.assertIn("开始备份时间", res.stdout)
        self.assertIn("结束备份时间", res.stdout)

    def test_backup_failure_logs_preserved(self):
        env = {
            "BACKUP_TEST": "42",
            "NOTIFY_DEBUG": "1",
            "MACHINE_NAME": "TestHost",
        }
        res = self.run_backup_script(env)
        self.assertEqual(res.returncode, 42)
        self.assertIn("TestHost 备份失败❌！", res.stdout)
        self.assertIn("错误码：42", res.stdout)
        self.assertIn("Catstar - 喵星备份日志", res.stdout)
        self.assertIn("开始备份：测试，只输出消息", res.stdout)
        self.assertNotIn("结束备份时间", res.stdout)

    def test_verbose_logging_output(self):
        env = {
            "BACKUP_TEST": "0",
            "NOTIFY_SEND_VERBOSE": "1",
            "NOTIFY_DEBUG": "1",
            "MACHINE_NAME": "TestHost",
        }
        res = self.run_backup_script(env)
        self.assertEqual(res.returncode, 0)
        self.assertIn("*** TestHost 开始备份时间:", res.stdout)
        self.assertIn("发送通知：TestHost 开始备份时间:", res.stdout)

    def test_tar_pipeline_failure_propagates_and_uses_env_password(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            bin_dir = Path(tmpdir)
            openssl_args_file = bin_dir / "openssl_args.txt"
            openssl_env_file = bin_dir / "openssl_env.txt"
            self._write_executable(bin_dir, "tar", "#!/bin/bash\nexit 2\n")
            self._write_executable(
                bin_dir,
                "openssl",
                f"#!/bin/bash\n"
                f'printf "%s\\n" "$@" > "{openssl_args_file}"\n'
                f'printf "%s" "$TAR_OPENSSL_PASSWORD" > "{openssl_env_file}"\n'
                f"cat >/dev/null\n"
                f"exit 0\n",
            )
            self._write_executable(bin_dir, "dd", "#!/bin/bash\ncat\n")
            self._write_executable(bin_dir, "ssh", "#!/bin/bash\ncat >/dev/null\n")

            env = {
                "PATH": f"{bin_dir}:{os.environ.get('PATH', '')}",
                "TAR_SSH_SERVER": "backup@example",
                "TAR_FILE_NAME": "root.tar.zst.enc",
                "TAR_OPENSSL_TYPE": "aes-256-cbc",
                "TAR_OPENSSL_PASSWORD": "super-secret-password",
                "NOTIFY_DEBUG": "1",
                "MACHINE_NAME": "TestHost",
            }
            res = self.run_backup_script(env)
            self.assertEqual(res.returncode, 2)
            self.assertIn("TestHost 备份失败❌！", res.stdout)
            self.assertIn("错误码：2", res.stdout)
            self.assertIn("开始备份：tar.zst", res.stdout)

            openssl_args = openssl_args_file.read_text(encoding="utf-8")
            self.assertIn("env:TAR_OPENSSL_PASSWORD", openssl_args)
            self.assertNotIn("super-secret-password", openssl_args)
            self.assertEqual(
                openssl_env_file.read_text(encoding="utf-8"), "super-secret-password"
            )

    def test_tar_exit_code_1_warns_and_succeeds(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            bin_dir = Path(tmpdir)
            self._write_executable(bin_dir, "tar", "#!/bin/bash\nexit 1\n")
            self._write_executable(bin_dir, "openssl", "#!/bin/bash\ncat\n")
            self._write_executable(bin_dir, "dd", "#!/bin/bash\ncat\n")
            self._write_executable(bin_dir, "ssh", "#!/bin/bash\ncat >/dev/null\n")

            env = {
                "PATH": f"{bin_dir}:{os.environ.get('PATH', '')}",
                "TAR_SSH_SERVER": "backup@example",
                "TAR_FILE_NAME": "root.tar.zst.enc",
                "TAR_OPENSSL_TYPE": "aes-256-cbc",
                "TAR_OPENSSL_PASSWORD": "secret",
                "NOTIFY_SEND_SUMMARY": "1",
                "NOTIFY_DEBUG": "1",
                "MACHINE_NAME": "TestHost",
            }
            res = self.run_backup_script(env)
            self.assertEqual(res.returncode, 0)
            self.assertIn("TestHost 备份完成✅", res.stdout)
            self.assertIn("警告：tar 打包期间部分文件发生变化（退出码 1）", res.stdout)
            self.assertIn("结束备份时间", res.stdout)

    def test_restic_cache_dir_from_cache_directory(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            bin_dir = Path(tmpdir)
            cache_capture = bin_dir / "restic_cache.txt"
            self._write_executable(
                bin_dir,
                "restic",
                f"#!/bin/bash\n"
                f'printf "%s" "$RESTIC_CACHE_DIR" > "{cache_capture}"\n'
                f"exit 0\n",
            )

            env = {
                "PATH": f"{bin_dir}:{os.environ.get('PATH', '')}",
                "CACHE_DIRECTORY": "/var/cache/catstar-backup:/var/cache/extra",
                "RESTIC_ROOT": "/tmp",
                "NOTIFY_SEND_SUMMARY": "1",
                "NOTIFY_DEBUG": "1",
                "MACHINE_NAME": "TestHost",
            }
            res = self.run_backup_script(env, unset_keys=("RESTIC_CACHE_DIR",))
            self.assertEqual(res.returncode, 0)
            self.assertEqual(
                cache_capture.read_text(encoding="utf-8"), "/var/cache/catstar-backup"
            )


if __name__ == "__main__":
    unittest.main()
