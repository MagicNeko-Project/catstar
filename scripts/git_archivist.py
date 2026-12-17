#!/usr/bin/env python3
"""
Git repository archival utility.

Backs up complete Git repositories (all branches, tags, and commits) into
verified standalone bundle files organized by repository path and month.
Includes change detection to avoid duplicate archives, temp repository reuse,
and a retention policy engine modeled after restic forget.
"""

from __future__ import annotations

import argparse
import logging
import os
import re
import shutil
import subprocess
import sys
import tempfile
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import TypeVar
from urllib.parse import urlparse

TIMESTAMP_FILENAME_PATTERN = re.compile(r"^(\d{8})_(\d{6})(?:_(\d+))?\.bundle$")
MONTH_DIRECTORY_PATTERN = re.compile(r"^\d{6}$")
INLINE_COMMENT_PATTERN = re.compile(r"\s+#.*$")
TIMESTAMP_FORMAT = "%Y%m%d_%H%M%S"
MONTH_FORMAT = "%Y%m"

logger = logging.getLogger("git_archivist")


PeriodKey = TypeVar("PeriodKey")


@dataclass(frozen=True)
class ArchiveBundle:
    """Represents a point-in-time Git bundle archive."""

    file_path: Path
    timestamp: datetime
    size_in_bytes: int


@dataclass(frozen=True)
class RetentionPolicy:
    """Retention rule configuration modeled after restic forget."""

    keep_last: int | None = None
    keep_daily: int | None = None
    keep_weekly: int | None = None
    keep_monthly: int | None = None
    keep_yearly: int | None = None

    @property
    def is_active(self) -> bool:
        """Determines whether any retention limits are active."""
        return any(
            criterion is not None
            for criterion in (
                self.keep_last,
                self.keep_daily,
                self.keep_weekly,
                self.keep_monthly,
                self.keep_yearly,
            )
        )


@dataclass(frozen=True)
class RepositoryExecutionSummary:
    """Execution status and statistics for an archived repository."""

    repository_identifier: str
    target_relative_path: Path
    bundle_created: bool
    skipped_unchanged: bool
    bundles_pruned_count: int
    error_message: str | None = None


def format_file_size(size_in_bytes: int) -> str:
    """Formats raw byte count into a human-readable string with units."""
    units = ("B", "KB", "MB", "GB", "TB")
    scaled_size = float(size_in_bytes)
    for unit in units:
        if scaled_size < 1024.0 or unit == "TB":
            if unit == "B":
                return f"{int(scaled_size)} B"
            return f"{scaled_size:.1f} {unit}"
        scaled_size /= 1024.0
    return f"{scaled_size:.1f} TB"


def run_git_command(
    arguments: list[str],
    working_directory: Path | None = None,
    capture_output: bool = True,
    check: bool = True,
) -> subprocess.CompletedProcess[str]:
    """Executes a git command with standard options and error reporting."""
    command = ["git"]
    if working_directory is not None:
        command.extend(["-C", str(working_directory)])
    command.extend(arguments)

    environment = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}

    return subprocess.run(
        command,
        capture_output=capture_output,
        text=True,
        check=check,
        env=environment,
    )


def is_remote_repository_url(source_address: str) -> bool:
    """Determines whether the source string is a remote Git URL."""
    remote_schemes = ("http://", "https://", "git://", "ssh://", "file://")
    if any(source_address.startswith(scheme) for scheme in remote_schemes):
        return True

    # Windows drive letter (e.g. C:\repo or D:/repo) is always a local path
    if re.match(r"^[a-zA-Z]:[\\/]", source_address):
        return False

    # Windows UNC network share path (e.g. \\server\share)
    if source_address.startswith(("\\\\", "//")):
        return False

    # Existing local filesystem entries are never remote URLs
    if Path(source_address).exists():
        return False

    # Identify SCP-style addresses (e.g. git@github.com:org/repo.git or host.com:org/repo.git)
    if ":" in source_address and not source_address.startswith(("/", ".")):
        host_segment, path_segment = source_address.split(":", 1)
        is_valid_scp_host = (
            len(host_segment) > 1
            and "/" not in host_segment
            and "\\" not in host_segment
        )
        if is_valid_scp_host and bool(path_segment.strip()):
            return True

    return False


def parse_remote_repository_relative_path(remote_url: str) -> Path:
    """Extracts the org/repo relative filesystem path from a remote URL."""
    cleaned_url = remote_url.strip().removesuffix(".git").rstrip("/")

    # Handle SCP-style addresses (git@host:org/repo)
    if ":" in cleaned_url and not any(
        cleaned_url.startswith(scheme)
        for scheme in ("http://", "https://", "git://", "ssh://")
    ):
        _, path_part = cleaned_url.split(":", 1)
        path_segments = [seg for seg in path_part.strip("/").split("/") if seg]
        if path_segments:
            return Path(*path_segments)

    # Handle standard URLs
    parsed_url = urlparse(cleaned_url)
    raw_path_segments = [seg for seg in parsed_url.path.strip("/").split("/") if seg]
    if not raw_path_segments:
        raise ValueError(f"Unable to extract repository path from URL: {remote_url}")

    return Path(*raw_path_segments)


def resolve_local_repository_relative_path(repository_path: Path) -> Path:
    """
    Resolves the relative path for a local repository.

    Prefers extracting org/repo from the remote origin URL if configured,
    falling back to the local directory name.
    """
    try:
        remote_output = run_git_command(
            ["remote", "get-url", "origin"],
            working_directory=repository_path,
        )
        origin_url = remote_output.stdout.strip()
        if origin_url:
            return parse_remote_repository_relative_path(origin_url)
    except (subprocess.CalledProcessError, ValueError):
        pass

    # Check any other remote if origin was not present
    try:
        remotes_output = run_git_command(
            ["remote"],
            working_directory=repository_path,
        )
        remote_names = [
            name for name in remotes_output.stdout.splitlines() if name.strip()
        ]
        for remote_name in remote_names:
            try:
                remote_url_output = run_git_command(
                    ["remote", "get-url", remote_name],
                    working_directory=repository_path,
                )
                remote_url = remote_url_output.stdout.strip()
                if remote_url:
                    return parse_remote_repository_relative_path(remote_url)
            except (subprocess.CalledProcessError, ValueError):
                continue
    except subprocess.CalledProcessError:
        pass

    return Path(repository_path.name)


def resolve_repository_destination_path(source_identifier: str) -> Path:
    """
    Resolves the relative destination path (<org>/<repo>) for a given repository source.

    Accepts remote URLs or local repository paths.
    """
    if is_remote_repository_url(source_identifier):
        return parse_remote_repository_relative_path(source_identifier)

    local_path = Path(source_identifier).resolve()
    if local_path.exists():
        return resolve_local_repository_relative_path(local_path)

    return Path(local_path.name)


def deduplicate_repository_sources(sources: Sequence[str]) -> list[str]:
    """
    Deduplicates repository sources by their resolved relative destination path.

    Preserves first-seen order across merged sources.
    """
    deduplicated_sources: list[str] = []
    seen_destinations: set[Path] = set()

    for source in sources:
        try:
            destination_path = resolve_repository_destination_path(source)
        except (ValueError, OSError, subprocess.CalledProcessError):
            destination_path = Path(source.strip().rstrip("/"))

        if destination_path not in seen_destinations:
            seen_destinations.add(destination_path)
            deduplicated_sources.append(source)

    return deduplicated_sources


def parse_repository_list_file(source: str | Path, is_stdin: bool = False) -> list[str]:
    """
    Parses a repository list file or standard input.

    - Strips leading and trailing whitespace.
    - Ignores blank lines.
    - Ignores whole-line comments starting with '#' or ';'.
    - Strips inline comments where '#' is preceded by whitespace (e.g. '<url>  # note').
    - Preserves '#' within URLs when not preceded by whitespace.
    """
    if is_stdin or str(source) == "-":
        raw_lines = sys.stdin.read().splitlines()
    else:
        file_path = Path(source).resolve()
        if not file_path.is_file():
            raise FileNotFoundError(f"Repository list file not found: {file_path}")
        try:
            with open(file_path, encoding="utf-8", errors="replace") as file_handle:
                raw_lines = file_handle.read().splitlines()
        except OSError as err:
            raise OSError(
                f"Failed to read repository list file '{file_path}': {err}"
            ) from err

    extracted_repositories: list[str] = []
    for line in raw_lines:
        stripped_line = line.strip()
        if not stripped_line or stripped_line.startswith(("#", ";")):
            continue

        cleaned_entry = INLINE_COMMENT_PATTERN.sub("", stripped_line).strip()
        if cleaned_entry:
            extracted_repositories.append(cleaned_entry)

    return extracted_repositories


def update_or_write_repository_list_file(
    target_path: Path,
    candidate_sources: Sequence[str],
    dry_run: bool = False,
) -> int:
    """
    Writes or updates the repository list file with candidate sources.

    - If target_path exists: preserves original lines/comments and appends only
      newly added repositories whose resolved destinations are not already in target_path.
    - If target_path does not exist: creates target_path and writes all deduplicated sources.
    - In dry_run mode: previews changes without modifying files.

    Returns the count of newly appended/written repositories.
    """
    if target_path.exists():
        existing_repositories = parse_repository_list_file(target_path)
        existing_destinations = {
            resolve_repository_destination_path(repo) for repo in existing_repositories
        }

        new_repositories_to_append: list[str] = []
        for candidate in candidate_sources:
            try:
                candidate_destination = resolve_repository_destination_path(candidate)
            except (ValueError, OSError, subprocess.CalledProcessError):
                candidate_destination = Path(candidate.strip().rstrip("/"))

            if candidate_destination not in existing_destinations:
                existing_destinations.add(candidate_destination)
                new_repositories_to_append.append(candidate)

        if not new_repositories_to_append:
            logger.debug("Repository list file is already up to date: %s", target_path)
            return 0

        if dry_run:
            logger.info(
                "Would append %d repositories to %s",
                len(new_repositories_to_append),
                target_path,
            )
            return len(new_repositories_to_append)

        try:
            existing_content = target_path.read_text(encoding="utf-8", errors="replace")
            if existing_content and not existing_content.endswith("\n"):
                existing_content += "\n"
            updated_content = (
                existing_content + "\n".join(new_repositories_to_append) + "\n"
            )

            temporary_file_path = (
                target_path.parent / f".{target_path.name}.tmp_{os.getpid()}"
            )
            temporary_file_path.write_text(updated_content, encoding="utf-8")
            temporary_file_path.replace(target_path)
        except OSError as err:
            raise OSError(
                f"Failed to update repository list file '{target_path}': {err}"
            ) from err

        logger.info(
            "Appended %d new repositories to %s",
            len(new_repositories_to_append),
            target_path,
        )
        return len(new_repositories_to_append)

    # Target path does not exist: create fresh file
    deduplicated = deduplicate_repository_sources(candidate_sources)

    if dry_run:
        logger.info("Would write %d repositories to %s", len(deduplicated), target_path)
        return len(deduplicated)

    try:
        target_path.parent.mkdir(parents=True, exist_ok=True)
        content_to_write = "\n".join(deduplicated) + ("\n" if deduplicated else "")
        temporary_file_path = (
            target_path.parent / f".{target_path.name}.tmp_{os.getpid()}"
        )
        temporary_file_path.write_text(content_to_write, encoding="utf-8")
        temporary_file_path.replace(target_path)
    except OSError as err:
        raise OSError(
            f"Failed to create repository list file '{target_path}': {err}"
        ) from err

    logger.info("Wrote %d repositories to %s", len(deduplicated), target_path)
    return len(deduplicated)


def inspect_local_repository_cleanliness(repository_path: Path) -> bool:
    """
    Verifies working tree cleanliness of a local repository.

    Logs a warning if uncommitted or untracked changes are detected.
    """
    try:
        bare_check = run_git_command(
            ["rev-parse", "--is-bare-repository"],
            working_directory=repository_path,
        )
        if bare_check.stdout.strip() == "true":
            return True
    except subprocess.CalledProcessError:
        return True

    try:
        status_output = run_git_command(
            ["status", "--porcelain"],
            working_directory=repository_path,
        )
        if status_output.stdout.strip():
            logger.warning(
                "Repository '%s' has uncommitted changes or untracked files; "
                "archiving committed refs and stashes only.",
                repository_path,
            )
            return False
    except subprocess.CalledProcessError:
        pass

    return True


def fetch_repository_references(repository_path: Path) -> dict[str, str]:
    """Retrieves all references and their commit hashes from a Git repository."""
    try:
        show_ref_output = run_git_command(
            ["show-ref", "--head"],
            working_directory=repository_path,
        )
    except subprocess.CalledProcessError as process_error:
        # Exit code 1 from show-ref indicates an empty repository with no refs
        if process_error.returncode == 1:
            return {}
        raise

    references_map: dict[str, str] = {}
    for line in show_ref_output.stdout.splitlines():
        line_stripped = line.strip()
        if not line_stripped:
            continue
        parts = line_stripped.split(maxsplit=1)
        if len(parts) == 2:
            commit_hash, reference_name = parts
            references_map[reference_name] = commit_hash

    # Discover active worktree HEADs which git bundle --all packages
    try:
        git_path_output = run_git_command(
            ["rev-parse", "--git-path", "worktrees"],
            working_directory=repository_path,
        )
        worktrees_directory = Path(git_path_output.stdout.strip())
        if not worktrees_directory.is_absolute():
            worktrees_directory = repository_path / worktrees_directory

        if worktrees_directory.is_dir():
            for worktree_entry in worktrees_directory.iterdir():
                if worktree_entry.is_dir() and (worktree_entry / "HEAD").is_file():
                    worktree_ref_name = f"worktrees/{worktree_entry.name}/HEAD"
                    rev_parse_output = run_git_command(
                        ["rev-parse", worktree_ref_name],
                        working_directory=repository_path,
                    )
                    references_map[worktree_ref_name] = rev_parse_output.stdout.strip()
    except (subprocess.CalledProcessError, OSError):
        pass

    return references_map


def fetch_bundle_references(bundle_path: Path) -> dict[str, str]:
    """Extracts reference names and commit hashes directly from a Git bundle."""
    list_heads_output = run_git_command(
        ["bundle", "list-heads", str(bundle_path)],
    )

    references_map: dict[str, str] = {}
    for line in list_heads_output.stdout.splitlines():
        line_stripped = line.strip()
        if not line_stripped:
            continue
        parts = line_stripped.split(maxsplit=1)
        if len(parts) == 2:
            commit_hash, reference_name = parts
            references_map[reference_name] = commit_hash

    return references_map


def is_repository_unchanged(repository_path: Path, latest_bundle_path: Path) -> bool:
    """Compares current repository references with the latest archived bundle."""
    if not latest_bundle_path.is_file():
        return False

    try:
        bundle_references = fetch_bundle_references(latest_bundle_path)
        repository_references = fetch_repository_references(repository_path)
        if not repository_references:
            return False
        return bundle_references == repository_references
    except (subprocess.CalledProcessError, OSError):
        return False


def verify_bundle_integrity(
    bundle_path: Path, working_directory: Path | None = None
) -> None:
    """Verifies that a Git bundle is valid and complete."""
    if working_directory is not None:
        run_git_command(
            ["bundle", "verify", str(bundle_path)],
            working_directory=working_directory,
        )
        return

    try:
        run_git_command(["bundle", "verify", str(bundle_path)])
    except subprocess.CalledProcessError as process_error:
        if "need a repository to verify a bundle" in process_error.stderr:
            with tempfile.TemporaryDirectory(
                prefix="git_archivist_verify_"
            ) as ephemeral_repo:
                run_git_command(["init", "--bare", ephemeral_repo])
                run_git_command(
                    ["bundle", "verify", str(bundle_path)],
                    working_directory=Path(ephemeral_repo),
                )
        else:
            raise


def update_latest_symlink(
    repository_archive_directory: Path,
    target_bundle_path: Path,
    leaf_name: str,
    dry_run: bool,
) -> None:
    """
    Atomically creates or updates the canonical repo_name.bundle symlink
    one directory above repository_archive_directory.

    Uses a relative symlink target (e.g. repo/202609/20260902_223000.bundle)
    so the archive directory can be moved safely.
    """
    symlink_parent_directory = repository_archive_directory.parent
    symlink_path = symlink_parent_directory / f"{leaf_name}.bundle"
    relative_target = (
        Path(repository_archive_directory.name)
        / target_bundle_path.parent.name
        / target_bundle_path.name
    )

    if dry_run:
        logger.info(
            "Would update symlink: %s -> %s", symlink_path.name, relative_target
        )
        return

    symlink_parent_directory.mkdir(parents=True, exist_ok=True)
    temporary_symlink_path = (
        symlink_parent_directory / f"{leaf_name}.bundle.tmp_{os.getpid()}"
    )

    if temporary_symlink_path.is_symlink() or temporary_symlink_path.exists():
        temporary_symlink_path.unlink()

    temporary_symlink_path.symlink_to(relative_target)
    temporary_symlink_path.replace(symlink_path)


def collect_repository_bundles(
    repository_archive_directory: Path,
) -> list[ArchiveBundle]:
    """
    Discovers all archived .bundle files within monthly subdirectories.

    Returns the archives sorted chronologically descending (newest first).
    """
    discovered_bundles: list[ArchiveBundle] = []

    if not repository_archive_directory.is_dir():
        return discovered_bundles

    for child_entry in repository_archive_directory.iterdir():
        if child_entry.is_dir() and MONTH_DIRECTORY_PATTERN.match(child_entry.name):
            for candidate_file in child_entry.glob("*.bundle"):
                if candidate_file.is_symlink():
                    continue
                match = TIMESTAMP_FILENAME_PATTERN.match(candidate_file.name)
                if match:
                    timestamp_string = f"{match.group(1)}_{match.group(2)}"
                    try:
                        parsed_timestamp = datetime.strptime(
                            timestamp_string, TIMESTAMP_FORMAT
                        ).replace(tzinfo=timezone.utc)
                    except ValueError:
                        continue

                    file_size = candidate_file.stat().st_size
                    discovered_bundles.append(
                        ArchiveBundle(
                            file_path=candidate_file,
                            timestamp=parsed_timestamp,
                            size_in_bytes=file_size,
                        )
                    )

    # Sort descending: newest bundle first
    discovered_bundles.sort(
        key=lambda item: (item.timestamp, item.file_path.name), reverse=True
    )
    return discovered_bundles


def collect_newest_bundle_per_period(
    sorted_bundles: list[ArchiveBundle],
    retention_limit: int | None,
    extract_period_key: Callable[[datetime], PeriodKey],
) -> list[ArchiveBundle]:
    """Selects the newest bundle for each unique time period up to retention_limit."""
    if retention_limit is None or retention_limit <= 0:
        return []

    newest_bundle_per_period: dict[PeriodKey, ArchiveBundle] = {}
    for bundle in sorted_bundles:
        period_key = extract_period_key(bundle.timestamp)
        if period_key not in newest_bundle_per_period:
            newest_bundle_per_period[period_key] = bundle

    return list(newest_bundle_per_period.values())[:retention_limit]


def evaluate_retention_candidates(
    bundles: list[ArchiveBundle],
    policy: RetentionPolicy,
) -> tuple[set[ArchiveBundle], set[ArchiveBundle]]:
    """
    Evaluates archive bundles against retention policies modeled after restic forget.

    Returns a tuple of (kept_bundles, prune_candidates).
    """
    if not policy.is_active or not bundles:
        return set(bundles), set()

    kept_bundles: set[ArchiveBundle] = set()

    # Rule 1: Keep last N snapshots
    if policy.keep_last is not None and policy.keep_last > 0:
        kept_bundles.update(bundles[: policy.keep_last])

    # Rule 2: Keep daily snapshots
    kept_bundles.update(
        collect_newest_bundle_per_period(
            bundles, policy.keep_daily, lambda timestamp: timestamp.date()
        )
    )

    # Rule 3: Keep weekly snapshots
    kept_bundles.update(
        collect_newest_bundle_per_period(
            bundles,
            policy.keep_weekly,
            lambda timestamp: (
                timestamp.isocalendar().year,
                timestamp.isocalendar().week,
            ),
        )
    )

    # Rule 4: Keep monthly snapshots
    kept_bundles.update(
        collect_newest_bundle_per_period(
            bundles,
            policy.keep_monthly,
            lambda timestamp: (timestamp.year, timestamp.month),
        )
    )

    # Rule 5: Keep yearly snapshots
    kept_bundles.update(
        collect_newest_bundle_per_period(
            bundles, policy.keep_yearly, lambda timestamp: timestamp.year
        )
    )

    prune_candidates = set(bundles) - kept_bundles
    return kept_bundles, prune_candidates


def apply_retention_policy(
    repository_archive_directory: Path,
    leaf_name: str,
    policy: RetentionPolicy,
    dry_run: bool,
) -> int:
    """
    Executes retention evaluation, removing expired archives and cleaning empty directories.

    Returns the count of pruned bundles.
    """
    if not policy.is_active:
        return 0

    all_bundles = collect_repository_bundles(repository_archive_directory)
    if not all_bundles:
        return 0

    kept_bundles, prune_candidates = evaluate_retention_candidates(all_bundles, policy)
    if not prune_candidates:
        logger.debug(
            "Retention policy: all %d bundles retained for '%s'.",
            len(kept_bundles),
            leaf_name,
        )
        return 0

    # Sort prune candidates chronologically for readable logging
    sorted_prune_list = sorted(prune_candidates, key=lambda item: item.timestamp)

    for bundle in sorted_prune_list:
        relative_display_path = bundle.file_path.relative_to(
            repository_archive_directory
        )
        formatted_size = format_file_size(bundle.size_in_bytes)
        if dry_run:
            logger.info(
                "Would prune: %s (%s, %s)",
                relative_display_path,
                formatted_size,
                bundle.timestamp.strftime("%Y-%m-%d %H:%M:%S"),
            )
        else:
            bundle.file_path.unlink()
            logger.info(
                "Pruned archive: %s (%s)", relative_display_path, formatted_size
            )

            # Prune parent monthly directory if now empty
            monthly_parent_directory = bundle.file_path.parent
            if monthly_parent_directory.is_dir() and not any(
                monthly_parent_directory.iterdir()
            ):
                monthly_parent_directory.rmdir()

    # Re-evaluate latest symlink health
    symlink_path = repository_archive_directory.parent / f"{leaf_name}.bundle"
    if symlink_path.is_symlink():
        symlink_broken = False
        try:
            target_path = (symlink_path.parent / os.readlink(symlink_path)).resolve()
            if not target_path.exists():
                symlink_broken = True
        except OSError:
            symlink_broken = True

        if symlink_broken:
            if kept_bundles:
                remaining_newest = max(kept_bundles, key=lambda item: item.timestamp)
                update_latest_symlink(
                    repository_archive_directory,
                    remaining_newest.file_path,
                    leaf_name,
                    dry_run=dry_run,
                )
            elif not dry_run:
                symlink_path.unlink()

    return len(prune_candidates)


def synchronize_remote_mirror(
    remote_url: str,
    mirror_directory: Path,
    verbose: bool,
) -> None:
    """
    Synchronizes a bare mirror repository for remote URLs.

    If an existing mirror exists, updates it incrementally; otherwise clones fresh.
    """
    if mirror_directory.exists():
        is_bare = False
        try:
            bare_check = run_git_command(
                ["rev-parse", "--is-bare-repository"],
                working_directory=mirror_directory,
            )
            is_bare = bare_check.stdout.strip() == "true"
        except subprocess.CalledProcessError:
            is_bare = False

        if is_bare:
            logger.debug("Updating existing bare mirror: %s", mirror_directory)
            run_git_command(
                ["remote", "update", "--prune"],
                working_directory=mirror_directory,
                capture_output=not verbose,
            )
            return

        # Existing directory is not a valid bare repo; recreate
        shutil.rmtree(mirror_directory)

    logger.debug("Cloning bare mirror from %s to %s...", remote_url, mirror_directory)
    mirror_directory.parent.mkdir(parents=True, exist_ok=True)
    clone_arguments = ["clone", "--mirror", "--bare"]
    if verbose:
        clone_arguments.append("--progress")
    clone_arguments.extend([remote_url, str(mirror_directory)])
    run_git_command(clone_arguments, capture_output=not verbose)


def archive_single_repository(
    source_identifier: str,
    destination_root: Path,
    retention_policy: RetentionPolicy,
    force: bool,
    dry_run: bool,
    keep_temp_repo: bool,
    custom_temp_directory: Path | None,
    verbose: bool,
) -> RepositoryExecutionSummary:
    """Processes a single repository, creating a verified bundle and applying retention."""
    is_remote = is_remote_repository_url(source_identifier)

    # 1. Resolve repository path and leaf identifier
    if is_remote:
        relative_repo_path = parse_remote_repository_relative_path(source_identifier)
        leaf_name = relative_repo_path.name
        source_is_local = False
    else:
        local_repo_path = Path(source_identifier).resolve()
        if not local_repo_path.exists():
            raise FileNotFoundError(
                f"Local repository does not exist: {local_repo_path}"
            )

        # Verify it is a git directory
        try:
            run_git_command(
                ["rev-parse", "--git-dir"], working_directory=local_repo_path
            )
        except subprocess.CalledProcessError as err:
            raise ValueError(
                f"Path is not a valid Git repository: {local_repo_path}"
            ) from err

        inspect_local_repository_cleanliness(local_repo_path)
        relative_repo_path = resolve_local_repository_relative_path(local_repo_path)
        leaf_name = relative_repo_path.name
        source_is_local = True

    repository_archive_directory = destination_root / relative_repo_path
    canonical_symlink_path = repository_archive_directory.parent / f"{leaf_name}.bundle"

    logger.info(
        "Processing repository: %s -> %s", source_identifier, relative_repo_path
    )

    # 2. Prepare working Git directory (local directly, or mirror clone for remote)
    temp_mirror_directory: Path | None = None
    working_git_path: Path

    if source_is_local:
        working_git_path = Path(source_identifier).resolve()
    else:
        if custom_temp_directory is not None:
            base_temp = custom_temp_directory.resolve()
        elif keep_temp_repo:
            base_temp = Path.home() / ".cache" / "git_archivist"
        else:
            base_temp = Path(tempfile.gettempdir()) / "git_archivist_repos"

        temp_mirror_directory = (base_temp / relative_repo_path).with_suffix(".git")
        synchronize_remote_mirror(
            source_identifier,
            temp_mirror_directory,
            verbose=verbose,
        )
        working_git_path = temp_mirror_directory

    bundle_created = False
    skipped_unchanged = False

    try:
        # 3. Check for unchanged state
        if not force and is_repository_unchanged(
            working_git_path, canonical_symlink_path
        ):
            logger.info(
                "Repository '%s' is unchanged; skipping bundle creation.",
                relative_repo_path,
            )
            skipped_unchanged = True
        else:
            # 4. Construct target destination path
            current_time = datetime.now(timezone.utc)
            month_folder_name = current_time.strftime(MONTH_FORMAT)
            base_timestamp_name = current_time.strftime(TIMESTAMP_FORMAT)
            timestamp_file_name = f"{base_timestamp_name}.bundle"
            target_bundle_path = (
                repository_archive_directory / month_folder_name / timestamp_file_name
            )
            collision_counter = 1
            while target_bundle_path.exists():
                timestamp_file_name = (
                    f"{base_timestamp_name}_{collision_counter}.bundle"
                )
                target_bundle_path = (
                    repository_archive_directory
                    / month_folder_name
                    / timestamp_file_name
                )
                collision_counter += 1

            if dry_run:
                logger.info(
                    "Would create bundle: %s",
                    target_bundle_path.relative_to(destination_root),
                )
                update_latest_symlink(
                    repository_archive_directory,
                    target_bundle_path,
                    leaf_name,
                    dry_run=True,
                )
                bundle_created = True
            else:
                target_bundle_path.parent.mkdir(parents=True, exist_ok=True)
                staged_bundle_path: Path | None = None
                published = False
                try:
                    with tempfile.NamedTemporaryFile(
                        dir=target_bundle_path.parent,
                        prefix=f".{target_bundle_path.name}.",
                        suffix=".tmp",
                        delete=False,
                    ) as handle:
                        staged_bundle_path = Path(handle.name)

                    logger.debug(
                        "Creating bundle: %s...",
                        target_bundle_path.relative_to(destination_root),
                    )

                    bundle_arguments = ["bundle", "create"]
                    if verbose:
                        bundle_arguments.append("--progress")
                    bundle_arguments.extend([str(staged_bundle_path), "--all"])
                    run_git_command(
                        bundle_arguments,
                        working_directory=working_git_path,
                        capture_output=not verbose,
                    )

                    logger.debug(
                        "Verifying bundle integrity for '%s'...",
                        target_bundle_path.name,
                    )
                    verify_bundle_integrity(
                        staged_bundle_path, working_directory=working_git_path
                    )

                    staged_bundle_path.replace(target_bundle_path)
                    published = True
                finally:
                    if not published:
                        if staged_bundle_path is not None:
                            staged_bundle_path.unlink(missing_ok=True)
                        if target_bundle_path.parent.is_dir() and not any(
                            target_bundle_path.parent.iterdir()
                        ):
                            target_bundle_path.parent.rmdir()

                update_latest_symlink(
                    repository_archive_directory,
                    target_bundle_path,
                    leaf_name,
                    dry_run=False,
                )
                bundle_size = target_bundle_path.stat().st_size
                logger.info(
                    "Archived successfully: %s (%s)",
                    target_bundle_path.name,
                    format_file_size(bundle_size),
                )
                bundle_created = True

        # 5. Apply retention policy
        pruned_count = apply_retention_policy(
            repository_archive_directory=repository_archive_directory,
            leaf_name=leaf_name,
            policy=retention_policy,
            dry_run=dry_run,
        )
        if pruned_count > 0:
            action_text = "Would prune" if dry_run else "Pruned"
            logger.info(
                "Retention: %s %d historical bundles for '%s'.",
                action_text,
                pruned_count,
                relative_repo_path,
            )

    finally:
        # 6. Clean up temporary mirror if requested
        if (
            is_remote
            and temp_mirror_directory is not None
            and not keep_temp_repo
            and temp_mirror_directory.exists()
        ):
            logger.debug("Removing temporary mirror: %s", temp_mirror_directory)
            shutil.rmtree(temp_mirror_directory)

    return RepositoryExecutionSummary(
        repository_identifier=source_identifier,
        target_relative_path=relative_repo_path,
        bundle_created=bundle_created,
        skipped_unchanged=skipped_unchanged,
        bundles_pruned_count=pruned_count,
    )


def list_archived_repositories(destination_root: Path) -> bool:
    """Lists all archived repositories and their snapshot bundles in destination."""
    if not destination_root.exists():
        logger.error("Destination directory does not exist: %s", destination_root)
        return False
    if not destination_root.is_dir():
        logger.error("Destination is not a directory: %s", destination_root)
        return False
    if not os.access(destination_root, os.R_OK | os.X_OK):
        raise PermissionError(
            f"Destination directory is not readable: {destination_root}"
        )

    # Find all directories that contain monthly archive folders
    discovered_repos: list[Path] = []
    for candidate_dir in destination_root.glob("**/*"):
        if not candidate_dir.is_dir() or MONTH_DIRECTORY_PATTERN.match(
            candidate_dir.name
        ):
            continue
        has_monthly_folder = any(
            sub.is_dir() and MONTH_DIRECTORY_PATTERN.match(sub.name)
            for sub in candidate_dir.iterdir()
        )
        if has_monthly_folder:
            discovered_repos.append(candidate_dir)

    if not discovered_repos:
        logger.info("No git archives found in: %s", destination_root)
        return True

    # Sort repositories alphabetically by relative path
    discovered_repos.sort(key=lambda p: str(p.relative_to(destination_root)))

    print(f"Archived Repositories in {destination_root}:")
    print("=" * 80)

    for repo_directory in discovered_repos:
        relative_repo = repo_directory.relative_to(destination_root)
        bundles = collect_repository_bundles(repo_directory)
        leaf_name = repo_directory.name
        symlink_path = repo_directory.parent / f"{leaf_name}.bundle"

        symlink_target_name = ""
        if symlink_path.is_symlink():
            try:
                symlink_target_name = os.readlink(symlink_path)
            except OSError:
                symlink_target_name = "(broken)"

        total_bytes = sum(b.size_in_bytes for b in bundles)
        total_size_string = format_file_size(total_bytes)

        print(f"\nRepository: {relative_repo}")
        if symlink_target_name:
            print(
                f"  Latest symlink: {symlink_path.relative_to(destination_root)} -> {symlink_target_name}"
            )
        print(f"  Snapshots ({len(bundles)} total, {total_size_string}):")

        for bundle in bundles:
            relative_bundle_path = bundle.file_path.relative_to(repo_directory)
            bundle_target_relative = str(
                Path(repo_directory.name) / relative_bundle_path
            )
            is_latest = bundle_target_relative == symlink_target_name
            latest_marker = " [latest]" if is_latest else ""
            timestamp_display = bundle.timestamp.strftime("%Y-%m-%d %H:%M:%S")
            size_display = format_file_size(bundle.size_in_bytes)
            print(
                f"    {relative_bundle_path!s:<28} {size_display:>10}  {timestamp_display}{latest_marker}"
            )

    print("\n" + "=" * 80)
    return True


def ensure_destination_available(destination: Path, dry_run: bool = False) -> None:
    """Ensures the destination exists and is writable, or can be created with parents=False."""
    if destination.exists():
        if not destination.is_dir():
            raise NotADirectoryError(f"Destination is not a directory: {destination}")
        if not os.access(destination, os.W_OK):
            raise PermissionError(
                f"Destination directory is not writable: {destination}"
            )
        return

    # If destination does not exist, it must be creatable directly inside an existing parent
    try:
        if not dry_run:
            destination.mkdir(parents=False, exist_ok=True)
        else:
            parent_directory = destination.parent
            if not parent_directory.exists() or not parent_directory.is_dir():
                raise FileNotFoundError(
                    f"Destination parent directory does not exist: {parent_directory}"
                )
            if not os.access(parent_directory, os.W_OK):
                raise PermissionError(
                    f"Destination parent directory is not writable: {parent_directory}"
                )
    except (FileNotFoundError, PermissionError, OSError) as error:
        raise OSError(
            f"Destination directory does not exist and cannot be created: {error}"
        ) from error


def build_argument_parser() -> argparse.ArgumentParser:
    """Constructs the command-line argument parser."""
    parser = argparse.ArgumentParser(
        prog="git_archivist.py",
        description="Archive Git repositories into verified bundles with restic-style retention management.",
    )

    parser.add_argument(
        "repositories",
        nargs="*",
        metavar="REPOSITORY",
        help="Local repository directories or remote Git clone URLs (HTTPS/SSH) to archive.",
    )

    parser.add_argument(
        "-i",
        "--input-file",
        type=str,
        default=None,
        metavar="PATH",
        help="Path to a text file containing repository URLs/paths (one per line), or '-' for standard input.",
    )

    parser.add_argument(
        "--write-input-file",
        nargs="?",
        const="",
        default=None,
        metavar="PATH",
        help="Write or update repository list file with deduplicated repositories. Defaults to -i file if PATH is omitted.",
    )

    parser.add_argument(
        "-d",
        "--destination",
        type=Path,
        required=True,
        metavar="PATH",
        help="Target root directory where archives will be organized and stored.",
    )

    parser.add_argument(
        "-f",
        "--force",
        action="store_true",
        help="Force creation of a new bundle even if repository refs are unchanged.",
    )

    parser.add_argument(
        "-n",
        "--dry-run",
        action="store_true",
        help="Simulate archival and retention actions without modifying the filesystem.",
    )

    parser.add_argument(
        "-l",
        "--list",
        action="store_true",
        help="List all archived repositories and their bundle snapshots in the destination.",
    )

    parser.add_argument(
        "-v",
        "--verbose",
        action="store_true",
        help="Enable detailed progress logging.",
    )

    parser.add_argument(
        "--temp-dir",
        type=Path,
        default=None,
        metavar="PATH",
        help="Base directory for temporary clone mirrors (defaults to system temp or user cache).",
    )

    parser.add_argument(
        "--keep-temp-repo",
        action="store_true",
        help="Preserve temporary bare clones instead of deleting them after archival.",
    )

    retention_group = parser.add_argument_group(
        "Retention Options (restic forget style)",
        "Configure automated pruning of historical bundle archives. Disabled if none specified.",
    )
    retention_group.add_argument(
        "--keep-last",
        type=int,
        metavar="N",
        help="Keep the N most recent bundles.",
    )
    retention_group.add_argument(
        "--keep-daily",
        type=int,
        metavar="N",
        help="Keep the most recent bundle for each of the last N days.",
    )
    retention_group.add_argument(
        "--keep-weekly",
        type=int,
        metavar="N",
        help="Keep the most recent bundle for each of the last N weeks.",
    )
    retention_group.add_argument(
        "--keep-monthly",
        type=int,
        metavar="N",
        help="Keep the most recent bundle for each of the last N months.",
    )
    retention_group.add_argument(
        "--keep-yearly",
        type=int,
        metavar="N",
        help="Keep the most recent bundle for each of the last N years.",
    )

    return parser


def main(arguments: Sequence[str] | None = None) -> int:
    """Main program entry point."""
    parser = build_argument_parser()
    parsed_args = parser.parse_args(arguments)

    log_level = logging.DEBUG if parsed_args.verbose else logging.INFO
    logging.basicConfig(
        level=log_level,
        format="%(asctime)s [%(levelname)s] %(message)s",
        datefmt="%Y-%m-%d %H:%M:%S",
    )
    logger.setLevel(log_level)

    destination_root = parsed_args.destination.resolve()

    if parsed_args.list:
        try:
            return 0 if list_archived_repositories(destination_root) else 1
        except (PermissionError, OSError) as error:
            logger.error("Destination error: %s", error)
            return 1

    try:
        ensure_destination_available(destination_root, dry_run=parsed_args.dry_run)
    except (NotADirectoryError, PermissionError, OSError) as error:
        logger.error("Destination error: %s", error)
        return 1

    # Ingest repositories from -i / --input-file if specified
    file_repositories: list[str] = []
    if parsed_args.input_file is not None:
        try:
            file_repositories = parse_repository_list_file(
                parsed_args.input_file,
                is_stdin=(parsed_args.input_file == "-"),
            )
        except (FileNotFoundError, OSError, PermissionError) as error:
            logger.error(
                "Failed to read input file '%s': %s", parsed_args.input_file, error
            )
            return 1

    raw_repositories = list(parsed_args.repositories) + file_repositories
    combined_repositories = deduplicate_repository_sources(raw_repositories)

    if not combined_repositories:
        parser.error(
            "At least one repository path or URL must be specified via arguments or -i/--input-file unless --list is used."
        )

    # Handle --write-input-file if requested
    if parsed_args.write_input_file is not None:
        target_write_string = parsed_args.write_input_file
        if target_write_string == "":
            if parsed_args.input_file is None:
                logger.error(
                    "--write-input-file requires an explicit PATH when -i/--input-file is omitted."
                )
                return 1
            if parsed_args.input_file == "-":
                logger.error(
                    "Cannot write to standard input; specify an explicit PATH for --write-input-file."
                )
                return 1
            target_write_path = Path(parsed_args.input_file).resolve()
        else:
            target_write_path = Path(target_write_string).resolve()

        try:
            update_or_write_repository_list_file(
                target_path=target_write_path,
                candidate_sources=combined_repositories,
                dry_run=parsed_args.dry_run,
            )
        except (OSError, PermissionError) as error:
            logger.error(
                "Error writing repository list file '%s': %s", target_write_path, error
            )
            return 1

    retention_policy = RetentionPolicy(
        keep_last=parsed_args.keep_last,
        keep_daily=parsed_args.keep_daily,
        keep_weekly=parsed_args.keep_weekly,
        keep_monthly=parsed_args.keep_monthly,
        keep_yearly=parsed_args.keep_yearly,
    )

    summaries: list[RepositoryExecutionSummary] = []

    for repository_source in combined_repositories:
        try:
            summary = archive_single_repository(
                source_identifier=repository_source,
                destination_root=destination_root,
                retention_policy=retention_policy,
                force=parsed_args.force,
                dry_run=parsed_args.dry_run,
                keep_temp_repo=parsed_args.keep_temp_repo,
                custom_temp_directory=parsed_args.temp_dir,
                verbose=parsed_args.verbose,
            )
            summaries.append(summary)
        except (
            subprocess.CalledProcessError,
            OSError,
            ValueError,
            FileNotFoundError,
        ) as error:
            error_detail = str(error)
            if isinstance(error, subprocess.CalledProcessError) and error.stderr:
                stderr_text = error.stderr.strip()
                if stderr_text:
                    error_detail = f"{error_detail}\n{stderr_text}"
            logger.error("Error processing '%s': %s", repository_source, error_detail)
            summaries.append(
                RepositoryExecutionSummary(
                    repository_identifier=repository_source,
                    target_relative_path=Path(repository_source),
                    bundle_created=False,
                    skipped_unchanged=False,
                    bundles_pruned_count=0,
                    error_message=error_detail,
                )
            )

    # Log batch summary
    created_count = sum(1 for s in summaries if s.bundle_created)
    skipped_count = sum(1 for s in summaries if s.skipped_unchanged)
    failed_count = sum(1 for s in summaries if s.error_message is not None)

    logger.info(
        "Archival batch summary: %d total, %d created, %d skipped unchanged, %d failed",
        len(summaries),
        created_count,
        skipped_count,
        failed_count,
    )

    return 1 if failed_count > 0 else 0


if __name__ == "__main__":
    sys.exit(main())
