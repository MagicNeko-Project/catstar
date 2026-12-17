#!/usr/bin/env python3
"""
Targeted Git commit metadata editor.

Edits one or more specified metadata fields across selected commits while
preserving the commit graph, trees, and all untouched metadata byte-for-byte.
"""

from __future__ import annotations

import argparse
import codecs
import hashlib
import os
import re
import subprocess
import sys
import tempfile
from collections.abc import Sequence
from dataclasses import dataclass, field, replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Literal

# --- Python < 3.14 compatibility (remove when requires-python >= 3.14) ---
if sys.version_info < (3, 14):

    class _CompatArgumentParser(argparse.ArgumentParser):
        """Backports Python 3.14 argparse integer-nargs option-value matching."""

        def _get_nargs_pattern(self, action: argparse.Action) -> str:
            if action.option_strings and isinstance(action.nargs, int):
                return f"([AO]{{{action.nargs}}})"
            return super()._get_nargs_pattern(action)

    def _create_argument_parser(
        *, prog: str, description: str, allow_abbrev: bool
    ) -> argparse.ArgumentParser:
        parser = _CompatArgumentParser(
            prog=prog, description=description, allow_abbrev=allow_abbrev
        )
        # CPython 3.14 uses this prefix-matched regex (via re.match), accepting e.g. -08:00.
        parser._negative_number_matcher = re.compile(r"-\.?\d")
        return parser
else:
    _create_argument_parser = argparse.ArgumentParser

OID_HEX_LENGTHS = frozenset({40, 64})
MAX_GIT_EPOCH = (1 << 63) - 1
EPOCH_START = datetime(1970, 1, 1, tzinfo=timezone.utc)
IN_PROGRESS_MARKERS = (
    "rebase-merge",
    "rebase-apply",
    "MERGE_HEAD",
    "CHERRY_PICK_HEAD",
    "REVERT_HEAD",
    "BISECT_LOG",
)
SIGNATURE_HEADERS = frozenset({b"gpgsig", b"gpgsig-sha256"})
TAG_SIGNATURE_MARKERS = (
    b"-----BEGIN PGP SIGNATURE-----",
    b"-----BEGIN PGP MESSAGE-----",
    b"-----BEGIN SSH SIGNATURE-----",
    b"-----BEGIN SIGNED MESSAGE-----",
)
INTERACTIVE_EDITOR_NAMES = frozenset(
    {"vi", "vim", "nvim", "nano", "pico", "joe", "ed", "ex"}
)
STRIPPED_GIT_ENV_VARS = frozenset(
    {
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_COMMON_DIR",
        "GIT_OBJECT_DIRECTORY",
        "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    }
)

TZ_PATTERN = re.compile(r"([+-])(\d{2}):?(\d{2})")
ISO_DATETIME_PATTERN = re.compile(
    r"(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2}):(\d{2})"
    r"(Z|z|[+-]\d{2}:?\d{2})"
)
RAW_TIMESTAMP_PATTERN = re.compile(r"@?(\d+)\s+(Z|z|[+-]\d{2}:?\d{2})")
IDENTITY_PATTERN = re.compile(r"(.+) <([^<>]+)>")
HEX_OID_PATTERN = re.compile(r"^[0-9a-f]+$")

ObjectFormat = Literal["sha1", "sha256"]


class GitEditError(Exception):
    """Raised when validation, pre-flight, or Git plumbing operations fail."""


@dataclass(frozen=True)
class PersonIdent:
    """Represents a raw Git author, committer, or tagger identity line."""

    name: bytes
    email: bytes
    epoch: int
    tz: bytes
    has_space_before_email: bool = True
    _raw: bytes | None = field(default=None, compare=False, repr=False)

    def serialize(self) -> bytes:
        """Serializes this identity into raw Git header value bytes."""
        if self._raw is not None:
            return self._raw
        sep = b" <" if self.has_space_before_email else b"<"
        return (
            self.name
            + sep
            + self.email
            + b"> "
            + str(self.epoch).encode("ascii")
            + b" "
            + self.tz
        )


@dataclass(frozen=True)
class HeaderEntry:
    """Represents a single logical header entry in a commit or tag object."""

    key: bytes
    value: bytes

    def serialize(self) -> bytes:
        """Serializes the header with single-space continuation lines."""
        return self.key + b" " + self.value.replace(b"\n", b"\n ")


@dataclass(frozen=True)
class RawCommit:
    """Lossless representation of a raw Git commit object."""

    tree: str
    parents: tuple[str, ...]
    author: PersonIdent
    committer: PersonIdent
    extra_headers: tuple[HeaderEntry, ...]
    message: bytes
    has_body_separator: bool = True


@dataclass(frozen=True)
class RawTag:
    """Lossless representation of a raw Git annotated tag object."""

    object_oid: str
    object_type: str
    tag: bytes
    tagger: PersonIdent | None
    extra_headers: tuple[HeaderEntry, ...]
    message: bytes
    has_body_separator: bool = True


@dataclass(frozen=True)
class RefEntry:
    """Represents one reference entry returned by git for-each-ref."""

    refname: str
    obj_type: str
    obj_oid: str
    peeled_type: str
    peeled_oid: str
    symref: str


@dataclass(frozen=True)
class WorktreeInfo:
    """Represents one Git worktree discovered via git worktree list."""

    path: Path
    is_bare: bool
    symbolic_ref: str | None
    detached_oid: str | None


@dataclass(frozen=True)
class RefUpdate:
    """Represents one reference update in an atomic CAS transaction."""

    refname: str
    old_oid: str
    new_oid: str
    no_deref: bool = False


@dataclass(frozen=True)
class RewritePlan:
    """Complete in-memory plan produced by Phase 1 before any disk writes."""

    oid_map: dict[str, str]
    rewritten_commits: dict[str, bytes]
    tag_oid_map: dict[str, str]
    rewritten_tags: dict[str, bytes]
    ref_updates: tuple[RefUpdate, ...]
    notes_tree_objects: dict[str, bytes] = field(default_factory=dict)
    notes_commit_objects: dict[str, bytes] = field(default_factory=dict)
    notes_commit_map: dict[str, str] = field(default_factory=dict)


@dataclass(frozen=True)
class EditSpec:
    """Normalized metadata edit specification across one or more fields."""

    author_identity: str | None = None
    author_name: str | None = None
    author_email: str | None = None
    author_date: str | None = None
    author_tz: str | None = None
    committer_identity: str | None = None
    committer_name: str | None = None
    committer_email: str | None = None
    committer_date: str | None = None
    committer_tz: str | None = None
    message_bytes: bytes | None = None
    message_text: str | None = None
    edit_interactive: bool = False
    replace_old: str | None = None
    replace_new: str | None = None
    regex_pattern: re.Pattern[str] | None = None
    regex_replacement: str | None = None

    def has_author_edit(self) -> bool:
        """Returns True if any author metadata field is targeted."""
        return any(
            v is not None
            for v in (
                self.author_identity,
                self.author_name,
                self.author_email,
                self.author_date,
                self.author_tz,
            )
        )

    def has_committer_edit(self) -> bool:
        """Returns True if any committer metadata field is targeted."""
        return any(
            v is not None
            for v in (
                self.committer_identity,
                self.committer_name,
                self.committer_email,
                self.committer_date,
                self.committer_tz,
            )
        )

    def has_message_edit(self) -> bool:
        """Returns True if commit message editing is configured."""
        return (
            self.message_text is not None
            or self.message_bytes is not None
            or self.edit_interactive
            or self.replace_old is not None
            or self.regex_pattern is not None
        )

    def has_any_edit(self) -> bool:
        """Returns True if at least one metadata edit operation is configured."""
        return (
            self.has_author_edit()
            or self.has_committer_edit()
            or self.has_message_edit()
        )

    def modified_fields(self) -> frozenset[str]:
        """Returns the set of canonical leaf fields authorized to change."""
        fields: set[str] = set()
        if self.author_identity is not None:
            fields.update(("author.name", "author.email"))
        if self.author_name is not None:
            fields.add("author.name")
        if self.author_email is not None:
            fields.add("author.email")
        if self.author_date is not None:
            fields.update(("author.epoch", "author.tz"))
        if self.author_tz is not None:
            fields.add("author.tz")
        if self.committer_identity is not None:
            fields.update(("committer.name", "committer.email"))
        if self.committer_name is not None:
            fields.add("committer.name")
        if self.committer_email is not None:
            fields.add("committer.email")
        if self.committer_date is not None:
            fields.update(("committer.epoch", "committer.tz"))
        if self.committer_tz is not None:
            fields.add("committer.tz")
        if self.has_message_edit():
            fields.add("message")
        return frozenset(fields)

    def reflog_summary(self) -> str:
        """Formats a concise deterministic reflog label for the active edits."""
        parts: list[str] = []
        checks: tuple[tuple[bool, str], ...] = (
            (self.author_identity is not None, "author"),
            (self.author_name is not None, "author-name"),
            (self.author_email is not None, "author-email"),
            (self.author_date is not None, "author-date"),
            (self.author_tz is not None, "author-tz"),
            (self.committer_identity is not None, "committer"),
            (self.committer_name is not None, "committer-name"),
            (self.committer_email is not None, "committer-email"),
            (self.committer_date is not None, "committer-date"),
            (self.committer_tz is not None, "committer-tz"),
            (self.has_message_edit(), "message"),
        )
        for active, label in checks:
            if active:
                parts.append(label)
        return f"git-edit ({', '.join(parts)})"


@dataclass(frozen=True)
class RepoContext:
    """Resolved paths and configuration for the target Git repository."""

    repo_path: Path
    git_dir: Path
    git_common_dir: Path
    is_bare: bool
    object_format: ObjectFormat
    explicit_repo: bool = False
    toplevel_path: Path | None = None


def validate_person_name(name: str) -> str:
    """Validates a Git author or committer name string."""
    if not name or name != name.strip():
        raise GitEditError(
            "Person name must be non-empty without leading or trailing whitespace."
        )
    if any(ch in name for ch in ("<", ">", "\r", "\n", "\x00")):
        raise GitEditError("Person name must not contain '<', '>', CR, LF, or NUL.")
    return name


def validate_person_email(email: str) -> str:
    """Validates a Git author or committer email string."""
    if not email:
        raise GitEditError("Person email must not be empty.")
    if any(ch.isspace() for ch in email) or "\x00" in email:
        raise GitEditError("Person email must not contain whitespace or NUL.")
    if any(ch in email for ch in ("<", ">", "\r", "\n")):
        raise GitEditError("Person email must not contain '<', '>', CR, or LF.")
    if email.count("@") != 1:
        raise GitEditError("Person email must contain exactly one '@'.")
    local_part, domain_part = email.split("@")
    if not local_part or not domain_part:
        raise GitEditError("Person email must have non-empty local and domain parts.")
    return email


def parse_identity(identity: str) -> tuple[str, str]:
    """Parses and validates a 'Name <email>' identity string."""
    match = IDENTITY_PATTERN.fullmatch(identity)
    if match is None:
        raise GitEditError("Identity must strictly match 'Name <email>'.")
    name = validate_person_name(match.group(1))
    email = validate_person_email(match.group(2))
    return name, email


def parse_timezone_offset(tz: str) -> bytes:
    """Parses a timezone offset into canonical 5-byte ASCII '[+-]HHMM'."""
    if tz in ("Z", "z"):
        return b"+0000"
    match = TZ_PATTERN.fullmatch(tz)
    if match is None:
        raise GitEditError(f"Invalid timezone offset: {tz!r}")
    sign, hh_str, mm_str = match.group(1), match.group(2), match.group(3)
    hh = int(hh_str)
    mm = int(mm_str)
    if not (0 <= hh <= 14 and 0 <= mm <= 59 and (hh < 14 or mm == 0)):
        raise GitEditError(f"Timezone offset out of range: {tz!r}")
    return f"{sign}{hh:02d}{mm:02d}".encode("ascii")


def _parse_git_epoch(digits: str, label: str, context: str | None = None) -> int:
    try:
        epoch = int(digits)
    except ValueError as exc:
        raise GitEditError(f"{label} exceeds integer digit limit.") from exc
    if epoch > MAX_GIT_EPOCH:
        detail = context if context is not None else str(epoch)
        raise GitEditError(f"{label} exceeds 64-bit signed maximum: {detail}")
    return epoch


def parse_git_timestamp(value: str) -> tuple[int, bytes]:
    """Parses ISO-8601 (with explicit tz) or raw Git timestamp into (epoch, tz)."""
    iso_match = ISO_DATETIME_PATTERN.fullmatch(value)
    if iso_match is not None:
        year = int(iso_match.group(1))
        month = int(iso_match.group(2))
        day = int(iso_match.group(3))
        hour = int(iso_match.group(4))
        minute = int(iso_match.group(5))
        second = int(iso_match.group(6))
        tz_bytes = parse_timezone_offset(iso_match.group(7))
        try:
            local_dt = datetime(
                year, month, day, hour, minute, second, tzinfo=timezone.utc
            )
        except ValueError as exc:
            raise GitEditError(f"Invalid calendar timestamp: {value!r}") from exc
        sign = 1 if tz_bytes[:1] == b"+" else -1
        hh = int(tz_bytes[1:3])
        mm = int(tz_bytes[3:5])
        offset = timedelta(hours=sign * hh, minutes=sign * mm)
        epoch = (local_dt - EPOCH_START - offset) // timedelta(seconds=1)
        if epoch < 0:
            raise GitEditError(f"Timestamp precedes Unix epoch: {value!r}")
        if epoch > MAX_GIT_EPOCH:
            raise GitEditError(
                f"Timestamp epoch exceeds 64-bit signed maximum: {value!r}"
            )
        return epoch, tz_bytes

    raw_match = RAW_TIMESTAMP_PATTERN.fullmatch(value)
    if raw_match is not None:
        epoch = _parse_git_epoch(raw_match.group(1), "Timestamp epoch", repr(value))
        tz_bytes = parse_timezone_offset(raw_match.group(2))
        return epoch, tz_bytes

    raise GitEditError(
        f"Invalid timestamp {value!r}; expected ISO-8601 with explicit timezone "
        "or '<epoch> <tz>'."
    )


def _validate_hex_oid(raw_oid: bytes, label: str) -> str:
    try:
        oid = raw_oid.decode("ascii")
    except UnicodeDecodeError as exc:
        raise GitEditError(f"Invalid non-ASCII {label} OID.") from exc
    if len(oid) not in OID_HEX_LENGTHS or HEX_OID_PATTERN.fullmatch(oid) is None:
        raise GitEditError(f"Invalid {label} OID: {oid!r}")
    return oid


def _parse_person_ident(raw: bytes) -> PersonIdent:
    gt_idx = raw.rfind(b"> ")
    if gt_idx == -1:
        raise GitEditError("Malformed person identity line: missing '> '.")
    lt_idx = raw.rfind(b"<", 0, gt_idx)
    if lt_idx == -1:
        raise GitEditError("Malformed person identity line: missing '<'.")
    if lt_idx > 0 and raw[lt_idx - 1 : lt_idx] == b" ":
        name = raw[: lt_idx - 1]
        has_space_before_email = True
    else:
        name = raw[:lt_idx]
        has_space_before_email = False
    email = raw[lt_idx + 1 : gt_idx]
    rest = raw[gt_idx + 2 :]
    parts = [part for part in rest.split(b" ") if part]
    if len(parts) != 2:
        raise GitEditError("Malformed person identity timestamp/timezone.")
    epoch_bytes, tz_bytes = parts
    if not epoch_bytes.isdigit():
        raise GitEditError("Malformed person identity epoch.")
    epoch = _parse_git_epoch(epoch_bytes.decode("ascii"), "Person identity epoch")
    try:
        tz_str = tz_bytes.decode("ascii")
    except UnicodeDecodeError as exc:
        raise GitEditError("Non-ASCII timezone in person identity.") from exc
    if TZ_PATTERN.fullmatch(tz_str) is None or len(tz_bytes) != 5:
        raise GitEditError(f"Malformed timezone in person identity: {tz_str!r}")
    return PersonIdent(
        name=name,
        email=email,
        epoch=epoch,
        tz=tz_bytes,
        has_space_before_email=has_space_before_email,
        _raw=raw,
    )


def _parse_header_entries(header_block: bytes) -> list[HeaderEntry]:
    if not header_block:
        raise GitEditError("Empty object header block.")
    lines = header_block.split(b"\n")
    entries: list[tuple[bytes, list[bytes]]] = []
    for line in lines:
        if line.startswith(b" "):
            if not entries:
                raise GitEditError("Unexpected continuation line at start of header.")
            entries[-1][1].append(line[1:])
        else:
            key, sep, first_val = line.partition(b" ")
            if not sep or not key:
                raise GitEditError(f"Malformed header line: {line!r}")
            entries.append((key, [first_val]))
    return [HeaderEntry(key=k, value=b"\n".join(vals)) for k, vals in entries]


def _split_object_header_and_body(
    data: bytes, obj_label: str
) -> tuple[bytes, bytes, bool]:
    if b"\x00" in data:
        raise GitEditError(f"Invalid {obj_label} object: contains NUL byte.")
    header_block, sep, message = data.partition(b"\n\n")
    if sep:
        return header_block, message, True
    if data.endswith(b"\n") and len(data) > 1:
        return data[:-1], b"", False
    raise GitEditError(f"Invalid {obj_label} object: missing header/body separator.")


def parse_commit(data: bytes) -> RawCommit:
    """Losslessly parses raw Git commit object bytes into RawCommit."""
    header_block, message, has_body_separator = _split_object_header_and_body(
        data, "commit"
    )
    entries = _parse_header_entries(header_block)
    idx = 0
    if idx >= len(entries) or entries[idx].key != b"tree":
        raise GitEditError("Invalid commit object: missing leading 'tree' header.")
    tree = _validate_hex_oid(entries[idx].value, "tree")
    idx += 1

    parents: list[str] = []
    while idx < len(entries) and entries[idx].key == b"parent":
        parents.append(_validate_hex_oid(entries[idx].value, "parent"))
        idx += 1

    if idx >= len(entries) or entries[idx].key != b"author":
        raise GitEditError("Invalid commit object: missing 'author' header.")
    author = _parse_person_ident(entries[idx].value)
    idx += 1

    if idx >= len(entries) or entries[idx].key != b"committer":
        raise GitEditError("Invalid commit object: missing 'committer' header.")
    committer = _parse_person_ident(entries[idx].value)
    idx += 1

    extra_headers = tuple(entries[idx:])
    reserved = {b"tree", b"parent", b"author", b"committer"}
    for entry in extra_headers:
        if entry.key in reserved:
            raise GitEditError(
                f"Out-of-order or duplicate header {entry.key!r} in commit."
            )

    return RawCommit(
        tree=tree,
        parents=tuple(parents),
        author=author,
        committer=committer,
        extra_headers=extra_headers,
        message=message,
        has_body_separator=has_body_separator,
    )


def serialize_commit(commit: RawCommit) -> bytes:
    """Serializes a RawCommit back into exact raw Git commit object bytes."""
    lines: list[bytes] = [b"tree " + commit.tree.encode("ascii")]
    for parent in commit.parents:
        lines.append(b"parent " + parent.encode("ascii"))
    lines.append(b"author " + commit.author.serialize())
    lines.append(b"committer " + commit.committer.serialize())
    for entry in commit.extra_headers:
        lines.append(entry.serialize())
    if commit.has_body_separator:
        raw = b"\n".join(lines) + b"\n\n" + commit.message
    else:
        if commit.message:
            raise GitEditError(
                "Cannot serialize non-empty commit message without body separator."
            )
        raw = b"\n".join(lines) + b"\n"
    if b"\x00" in raw:
        raise GitEditError("Serialized commit object must not contain NUL bytes.")
    return raw


def parse_tag(data: bytes) -> RawTag:
    """Losslessly parses raw Git annotated tag object bytes into RawTag."""
    header_block, message, has_body_separator = _split_object_header_and_body(
        data, "tag"
    )
    entries = _parse_header_entries(header_block)
    idx = 0
    if idx >= len(entries) or entries[idx].key != b"object":
        raise GitEditError("Invalid tag object: missing 'object' header.")
    object_oid = _validate_hex_oid(entries[idx].value, "object")
    idx += 1

    if idx >= len(entries) or entries[idx].key != b"type":
        raise GitEditError("Invalid tag object: missing 'type' header.")
    try:
        object_type = entries[idx].value.decode("ascii")
    except UnicodeDecodeError as exc:
        raise GitEditError("Invalid non-ASCII tag object type.") from exc
    if object_type not in ("commit", "tree", "blob", "tag"):
        raise GitEditError(f"Invalid tag object type: {object_type!r}")
    idx += 1

    if idx >= len(entries) or entries[idx].key != b"tag":
        raise GitEditError("Invalid tag object: missing 'tag' header.")
    tag_name = entries[idx].value
    idx += 1

    tagger: PersonIdent | None = None
    if idx < len(entries) and entries[idx].key == b"tagger":
        tagger = _parse_person_ident(entries[idx].value)
        idx += 1

    extra_headers = tuple(entries[idx:])
    reserved = {b"object", b"type", b"tag", b"tagger"}
    for entry in extra_headers:
        if entry.key in reserved:
            raise GitEditError(
                f"Out-of-order or duplicate header {entry.key!r} in tag."
            )

    return RawTag(
        object_oid=object_oid,
        object_type=object_type,
        tag=tag_name,
        tagger=tagger,
        extra_headers=extra_headers,
        message=message,
        has_body_separator=has_body_separator,
    )


def serialize_tag(tag: RawTag) -> bytes:
    """Serializes a RawTag back into exact raw Git tag object bytes."""
    lines: list[bytes] = [
        b"object " + tag.object_oid.encode("ascii"),
        b"type " + tag.object_type.encode("ascii"),
        b"tag " + tag.tag,
    ]
    if tag.tagger is not None:
        lines.append(b"tagger " + tag.tagger.serialize())
    for entry in tag.extra_headers:
        lines.append(entry.serialize())
    if tag.has_body_separator:
        raw = b"\n".join(lines) + b"\n\n" + tag.message
    else:
        if tag.message:
            raise GitEditError(
                "Cannot serialize non-empty tag message without body separator."
            )
        raw = b"\n".join(lines) + b"\n"
    if b"\x00" in raw:
        raise GitEditError("Serialized tag object must not contain NUL bytes.")
    return raw


def _compute_object_oid(
    obj_type: Literal["commit", "tag", "tree"],
    raw_bytes: bytes,
    object_format: ObjectFormat,
) -> str:
    prefix = f"{obj_type} {len(raw_bytes)}\x00".encode("ascii")
    hasher = hashlib.sha256() if object_format == "sha256" else hashlib.sha1()
    hasher.update(prefix)
    hasher.update(raw_bytes)
    return hasher.hexdigest()


def _find_tag_signature_offset(message: bytes) -> int | None:
    last_offset: int | None = None
    pos = 0
    length = len(message)
    while pos < length:
        nl = message.find(b"\n", pos)
        line = message[pos:] if nl == -1 else message[pos:nl]
        if any(line.startswith(marker) for marker in TAG_SIGNATURE_MARKERS):
            last_offset = pos
        if nl == -1:
            break
        pos = nl + 1
    return last_offset


def _has_tag_signature(tag: RawTag) -> bool:
    if any(entry.key in SIGNATURE_HEADERS for entry in tag.extra_headers):
        return True
    return _find_tag_signature_offset(tag.message) is not None


def _strip_tag_signature(tag: RawTag) -> RawTag:
    new_headers = tuple(
        entry for entry in tag.extra_headers if entry.key not in SIGNATURE_HEADERS
    )
    offset = _find_tag_signature_offset(tag.message)
    new_message = tag.message[:offset] if offset is not None else tag.message
    return RawTag(
        object_oid=tag.object_oid,
        object_type=tag.object_type,
        tag=tag.tag,
        tagger=tag.tagger,
        extra_headers=new_headers,
        message=new_message,
        has_body_separator=tag.has_body_separator,
    )


def _commit_encoding(commit: RawCommit) -> str:
    encodings = [e.value for e in commit.extra_headers if e.key == b"encoding"]
    if not encodings:
        return "utf-8"
    if len(encodings) > 1:
        raise GitEditError("Commit contains multiple 'encoding' headers.")
    try:
        charset = encodings[0].decode("ascii")
    except UnicodeDecodeError as exc:
        raise GitEditError("Commit 'encoding' header is not valid ASCII.") from exc
    try:
        codec_info = codecs.lookup(charset)
    except LookupError as exc:
        raise GitEditError(f"Unknown commit encoding: {charset!r}") from exc
    if codec_info.name.startswith("iso2022"):
        raise GitEditError(
            f"ASCII-incompatible commit encoding is not supported: {charset!r}"
        )
    probe_bytes = bytes(range(1, 0x80)) + b"\\u0041\x1b$B\x1b$@\x1b(J"
    probe_text = probe_bytes.decode("ascii")
    try:
        if (
            probe_bytes.decode(charset) != probe_text
            or probe_text.encode(charset) != probe_bytes
        ):
            raise GitEditError(
                f"ASCII-incompatible commit encoding is not supported: {charset!r}"
            )
    except (UnicodeError, LookupError) as exc:
        raise GitEditError(
            f"ASCII-incompatible commit encoding is not supported: {charset!r}"
        ) from exc
    return charset


def _encode_for_commit(text: str, charset: str, field_label: str) -> bytes:
    if "\x00" in text:
        raise GitEditError(f"{field_label} must not contain NUL bytes.")
    try:
        encoded = text.encode(charset)
    except (UnicodeError, LookupError) as exc:
        raise GitEditError(
            f"Cannot encode {field_label} using commit encoding {charset!r}: {exc}"
        ) from exc
    if b"\x00" in encoded:
        raise GitEditError(
            f"Encoded {field_label} contains NUL bytes for encoding {charset!r}."
        )
    return encoded


def _decode_for_commit(raw: bytes, charset: str, field_label: str) -> str:
    try:
        return raw.decode(charset)
    except (UnicodeError, LookupError) as exc:
        raise GitEditError(
            f"Cannot decode {field_label} using commit encoding {charset!r}: {exc}"
        ) from exc


def _run_git(
    target: Path | RepoContext,
    args: Sequence[str],
    *,
    input_bytes: bytes | None = None,
    check: bool = True,
    explicit_repo: bool = False,
) -> subprocess.CompletedProcess[bytes]:
    if isinstance(target, RepoContext):
        repo_path = target.repo_path
        allow_bare = target.explicit_repo
        strip_env = target.explicit_repo
    else:
        repo_path = target
        allow_bare = explicit_repo
        strip_env = explicit_repo
    env = {
        key: val
        for key, val in os.environ.items()
        if not (strip_env and key in STRIPPED_GIT_ENV_VARS)
    }
    env["GIT_TERMINAL_PROMPT"] = "0"
    cmd: list[str] = ["git", "--no-replace-objects"]
    if allow_bare:
        cmd.extend(["-c", "safe.bareRepository=all"])
    cmd.extend(["-C", str(repo_path)])
    cmd.extend(args)
    return subprocess.run(
        cmd, input=input_bytes, capture_output=True, check=check, env=env
    )


def _resolve_repo_path(repo_dir: Path, raw_git_path: str) -> Path:
    path = Path(raw_git_path)
    if not path.is_absolute():
        path = repo_dir / path
    return path.resolve()


def _discover_repo_context(repo_path: Path, explicit_repo: bool = False) -> RepoContext:
    if not repo_path.exists():
        raise GitEditError(f"Repository path does not exist: {repo_path}")
    res = _run_git(
        repo_path,
        ["rev-parse", "--git-dir", "--git-common-dir", "--is-bare-repository"],
        check=False,
        explicit_repo=explicit_repo,
    )
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Not a Git repository ({repo_path}): {err}")
    lines = res.stdout.decode("utf-8", errors="replace").splitlines()
    if len(lines) != 3:
        raise GitEditError("Unexpected output from git rev-parse.")
    git_dir = _resolve_repo_path(repo_path, lines[0])
    git_common_dir = _resolve_repo_path(repo_path, lines[1])
    is_bare = lines[2].strip() == "true"

    fmt_res = _run_git(
        repo_path,
        ["rev-parse", "--show-object-format"],
        check=False,
        explicit_repo=explicit_repo,
    )
    if fmt_res.returncode != 0:
        err = fmt_res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to determine repository format: {err}")
    fmt_str = fmt_res.stdout.decode("ascii", errors="replace").strip()
    if fmt_str not in ("sha1", "sha256"):
        raise GitEditError(f"Unsupported object format: {fmt_str!r}")
    object_format: ObjectFormat = "sha256" if fmt_str == "sha256" else "sha1"

    toplevel_path: Path | None = None
    if not is_bare:
        top_res = _run_git(
            repo_path,
            ["rev-parse", "--show-toplevel"],
            check=False,
            explicit_repo=explicit_repo,
        )
        if top_res.returncode == 0:
            top_line = top_res.stdout.decode("utf-8", errors="surrogateescape").strip()
            if top_line:
                toplevel_path = _resolve_repo_path(repo_path, top_line)

    return RepoContext(
        repo_path=repo_path,
        git_dir=git_dir,
        git_common_dir=git_common_dir,
        is_bare=is_bare,
        object_format=object_format,
        explicit_repo=explicit_repo,
        toplevel_path=toplevel_path,
    )


def _check_in_progress_ops(ctx: RepoContext) -> None:
    candidate_dirs: list[Path] = [ctx.git_dir]
    if ctx.git_common_dir != ctx.git_dir:
        candidate_dirs.append(ctx.git_common_dir)
    worktrees_dir = ctx.git_common_dir / "worktrees"
    if worktrees_dir.is_dir():
        for entry in sorted(worktrees_dir.iterdir()):
            if entry.is_dir():
                candidate_dirs.append(entry)
    for gdir in candidate_dirs:
        for marker in IN_PROGRESS_MARKERS:
            if (gdir / marker).exists():
                raise GitEditError(
                    f"In-progress Git operation detected ({marker} in {gdir})."
                )


def _head_status(ctx: RepoContext) -> tuple[str | None, str | None]:
    """Returns (symbolic_refname, detached_head_commit_oid)."""
    sym = _run_git(ctx, ["symbolic-ref", "-q", "HEAD"], check=False)
    if sym.returncode == 0:
        return sym.stdout.decode("utf-8", errors="surrogateescape").strip(), None
    head_res = _run_git(
        ctx, ["rev-parse", "--verify", "-q", "HEAD^{commit}"], check=False
    )
    if head_res.returncode == 0:
        return None, head_res.stdout.decode("ascii").strip()
    return None, None


def _is_current_worktree(ctx: RepoContext, wt: WorktreeInfo) -> bool:
    if ctx.is_bare:
        return wt.is_bare
    if wt.is_bare:
        return False
    if ctx.toplevel_path is not None:
        return wt.path.resolve() == ctx.toplevel_path
    return wt.path.resolve() == ctx.repo_path.resolve()


def _discover_worktrees(ctx: RepoContext) -> list[WorktreeInfo]:
    res = _run_git(ctx, ["worktree", "list", "--porcelain", "-z"], check=False)
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to list repository worktrees: {err}")

    worktrees: list[WorktreeInfo] = []
    for stanza in res.stdout.split(b"\x00\x00"):
        if not stanza:
            continue
        fields = [
            item.decode("utf-8", errors="surrogateescape")
            for item in stanza.split(b"\x00")
            if item
        ]
        wt_path: Path | None = None
        is_bare = False
        head_oid: str | None = None
        symbolic_ref: str | None = None
        is_detached = False
        for line in fields:
            if line.startswith("worktree "):
                wt_path = Path(line[len("worktree ") :])
            elif line == "bare":
                is_bare = True
            elif line.startswith("HEAD "):
                head_oid = line[len("HEAD ") :].strip()
            elif line.startswith("branch "):
                symbolic_ref = line[len("branch ") :].strip()
            elif line == "detached":
                is_detached = True
        if wt_path is None:
            continue

        detached_oid: str | None = None
        if is_detached and head_oid and set(head_oid) != {"0"}:
            detached_oid = head_oid

        worktrees.append(
            WorktreeInfo(
                path=wt_path,
                is_bare=is_bare,
                symbolic_ref=symbolic_ref,
                detached_oid=detached_oid,
            )
        )

    return worktrees


def _check_clean_worktree(
    ctx: RepoContext, worktrees: Sequence[WorktreeInfo], allow_dirty: bool
) -> None:
    if allow_dirty:
        return
    for wt in worktrees:
        if wt.is_bare or not wt.path.is_dir():
            continue
        inside_wt = _run_git(
            wt.path,
            ["rev-parse", "--is-inside-work-tree"],
            check=False,
            explicit_repo=True,
        )
        if (
            inside_wt.returncode != 0
            or inside_wt.stdout.decode("ascii", errors="replace").strip() != "true"
        ):
            continue
        status = _run_git(
            wt.path,
            ["status", "--porcelain=v1", "--untracked-files=no", "-z"],
            check=False,
            explicit_repo=True,
        )
        if status.returncode != 0:
            err = status.stderr.decode("utf-8", errors="replace").strip()
            raise GitEditError(
                f"Failed to inspect repository status in {wt.path}: {err}"
            )
        if status.stdout:
            raise GitEditError(
                f"Working tree or index in {wt.path} has uncommitted tracked "
                "changes (pass --allow-dirty to override)."
            )

    if (
        not ctx.explicit_repo
        and not ctx.is_bare
        and (
            "GIT_WORK_TREE" in os.environ
            or "GIT_DIR" in os.environ
            or "GIT_INDEX_FILE" in os.environ
        )
    ):
        inside_wt = _run_git(ctx, ["rev-parse", "--is-inside-work-tree"], check=False)
        if (
            inside_wt.returncode == 0
            and inside_wt.stdout.decode("ascii", errors="replace").strip() == "true"
        ):
            status = _run_git(
                ctx,
                ["status", "--porcelain=v1", "--untracked-files=no", "-z"],
                check=False,
            )
            if status.returncode != 0:
                err = status.stderr.decode("utf-8", errors="replace").strip()
                raise GitEditError(f"Failed to inspect repository status: {err}")
            if status.stdout:
                raise GitEditError(
                    "Working tree or index has uncommitted tracked changes "
                    "(pass --allow-dirty to override)."
                )


def _check_grafts(ctx: RepoContext) -> None:
    grafts = ctx.git_common_dir / "info" / "grafts"
    if not grafts.is_file():
        return
    raw = grafts.read_bytes()
    for line in raw.splitlines():
        stripped = line.strip()
        if stripped and not stripped.startswith(b"#"):
            raise GitEditError(f"Repository uses unsupported grafts file: {grafts}")


def _read_shallow_oids(ctx: RepoContext) -> set[str]:
    shallow = ctx.git_common_dir / "shallow"
    if not shallow.is_file():
        return set()
    oids: set[str] = set()
    for line in shallow.read_bytes().splitlines():
        stripped = line.strip()
        if stripped:
            oids.add(_validate_hex_oid(stripped, "shallow"))
    return oids


def _verify_commit_oid(ctx: RepoContext, rev: str) -> str:
    res = _run_git(
        ctx,
        ["rev-parse", "--verify", "--end-of-options", f"{rev}^{{commit}}"],
        check=False,
    )
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Invalid commit revision {rev!r}: {err}")
    return res.stdout.decode("ascii").strip()


def _list_refs(ctx: RepoContext, prefix: str) -> list[RefEntry]:
    fmt = (
        "%(refname)%00%(objecttype)%00%(objectname)%00"
        "%(*objecttype)%00%(*objectname)%00%(symref)"
    )
    res = _run_git(
        ctx,
        ["for-each-ref", f"--format={fmt}", prefix],
        check=False,
    )
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to list refs under {prefix!r}: {err}")
    refs: list[RefEntry] = []
    for line in res.stdout.decode("utf-8", errors="surrogateescape").splitlines():
        if not line:
            continue
        parts = line.split("\x00")
        if len(parts) != 6:
            raise GitEditError(f"Unexpected for-each-ref record: {line!r}")
        refs.append(
            RefEntry(
                refname=parts[0],
                obj_type=parts[1],
                obj_oid=parts[2],
                peeled_type=parts[3],
                peeled_oid=parts[4],
                symref=parts[5],
            )
        )
    return refs


def _check_no_symbolic_refs(entries: Sequence[RefEntry]) -> None:
    for entry in entries:
        if entry.symref:
            raise GitEditError(
                f"Symbolic ref {entry.refname} -> {entry.symref} is not supported."
            )


def _peel_tag_refs(ctx: RepoContext, tag_refs: Sequence[RefEntry]) -> list[RefEntry]:
    """Recursively peels tag-of-tag entries beyond git for-each-ref's single hop."""
    pending = {
        entry.peeled_oid
        for entry in tag_refs
        if entry.obj_type == "tag" and entry.peeled_type == "tag" and entry.peeled_oid
    }
    if not pending:
        return list(tag_refs)

    peeled_cache: dict[str, tuple[str, str]] = {}
    while pending:
        batch = _cat_file_batch(ctx, sorted(pending))
        next_pending: set[str] = set()
        for oid, (obj_type, payload) in batch.items():
            if obj_type == "tag":
                parsed = parse_tag(payload)
                peeled_cache[oid] = (parsed.object_type, parsed.object_oid)
                if (
                    parsed.object_type == "tag"
                    and parsed.object_oid not in peeled_cache
                    and parsed.object_oid not in batch
                ):
                    next_pending.add(parsed.object_oid)
            else:
                peeled_cache[oid] = (obj_type, oid)
        pending = next_pending

    resolved: list[RefEntry] = []
    for entry in tag_refs:
        if entry.obj_type != "tag" or entry.peeled_type != "tag":
            resolved.append(entry)
            continue
        cur_type = entry.peeled_type
        cur_oid = entry.peeled_oid
        visited = {entry.obj_oid}
        while cur_type == "tag" and cur_oid in peeled_cache and cur_oid not in visited:
            visited.add(cur_oid)
            cur_type, cur_oid = peeled_cache[cur_oid]
        resolved.append(replace(entry, peeled_type=cur_type, peeled_oid=cur_oid))
    return resolved


def _resolve_target_commits(
    ctx: RepoContext,
    commits: Sequence[str],
    ranges: Sequence[str],
    roots: Sequence[str],
    use_all: bool,
    updatable_tip_oids: Sequence[str],
) -> list[str]:
    if use_all and (commits or ranges or roots):
        raise GitEditError("--all cannot be combined with -c, -r, or --root.")
    if not (use_all or commits or ranges or roots):
        raise GitEditError(
            "At least one target selector (-c, -r, --root, or --all) is required."
        )

    ordered: list[str] = []
    seen: set[str] = set()

    def _add(oid: str) -> None:
        if oid not in seen:
            seen.add(oid)
            ordered.append(oid)

    for rev in commits:
        _add(_verify_commit_oid(ctx, rev))

    for spec in ranges:
        if "..." in spec:
            raise GitEditError(
                f"Symmetric difference range '...' is not supported: {spec!r}"
            )
        if ".." not in spec:
            raise GitEditError(f"Range must use two-dot syntax 'A..B': {spec!r}")
        parts = spec.split("..")
        if len(parts) != 2 or not parts[0] or not parts[1]:
            raise GitEditError(f"Invalid two-dot range specification: {spec!r}")
        start_oid = _verify_commit_oid(ctx, parts[0])
        end_oid = _verify_commit_oid(ctx, parts[1])
        rev_res = _run_git(
            ctx,
            ["rev-list", "--stdin"],
            input_bytes=f"{end_oid}\n^{start_oid}\n".encode("ascii"),
            check=False,
        )
        if rev_res.returncode != 0:
            err = rev_res.stderr.decode("utf-8", errors="replace").strip()
            raise GitEditError(f"Failed to expand range {spec!r}: {err}")
        range_oids = [
            line.strip()
            for line in rev_res.stdout.decode("ascii").splitlines()
            if line.strip()
        ]
        if not range_oids:
            raise GitEditError(f"Range {spec!r} resolved to zero commits.")
        for oid in range_oids:
            _add(oid)

    for rev in roots:
        root_oid = _verify_commit_oid(ctx, rev)
        rev_res = _run_git(
            ctx,
            ["rev-list", "--stdin"],
            input_bytes=f"{root_oid}\n".encode("ascii"),
            check=False,
        )
        if rev_res.returncode != 0:
            err = rev_res.stderr.decode("utf-8", errors="replace").strip()
            raise GitEditError(f"Failed to expand --root {rev!r}: {err}")
        root_oids = [
            line.strip()
            for line in rev_res.stdout.decode("ascii").splitlines()
            if line.strip()
        ]
        if not root_oids:
            raise GitEditError(f"--root {rev!r} resolved to zero commits.")
        for oid in root_oids:
            _add(oid)

    if use_all:
        if not updatable_tip_oids:
            raise GitEditError("--all resolved to zero commits.")
        stdin_bytes = ("\n".join(updatable_tip_oids) + "\n").encode("ascii")
        rev_res = _run_git(
            ctx,
            ["rev-list", "--stdin"],
            input_bytes=stdin_bytes,
            check=False,
        )
        if rev_res.returncode != 0:
            err = rev_res.stderr.decode("utf-8", errors="replace").strip()
            raise GitEditError(f"Failed to expand --all: {err}")
        all_oids = [
            line.strip()
            for line in rev_res.stdout.decode("ascii").splitlines()
            if line.strip()
        ]
        if not all_oids:
            raise GitEditError("--all resolved to zero commits.")
        for oid in all_oids:
            _add(oid)

    return ordered


def _cat_file_batch(
    ctx: RepoContext, oids: Sequence[str]
) -> dict[str, tuple[str, bytes]]:
    if not oids:
        return {}
    unique_oids = list(dict.fromkeys(oids))
    stdin_bytes = ("\n".join(unique_oids) + "\n").encode("ascii")
    res = _run_git(ctx, ["cat-file", "--batch"], input_bytes=stdin_bytes, check=False)
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"git cat-file --batch failed: {err}")

    data = res.stdout
    pos = 0
    result: dict[str, tuple[str, bytes]] = {}
    while pos < len(data):
        nl = data.find(b"\n", pos)
        if nl == -1:
            raise GitEditError("Truncated header in git cat-file --batch output.")
        header = data[pos:nl].decode("ascii", errors="replace")
        parts = header.split(" ")
        if len(parts) == 2 and parts[1] == "missing":
            raise GitEditError(f"Missing Git object: {parts[0]}")
        if len(parts) != 3:
            raise GitEditError(f"Malformed git cat-file --batch header: {header!r}")
        oid, obj_type, size_str = parts
        size = int(size_str)
        body_start = nl + 1
        body_end = body_start + size
        if body_end > len(data):
            raise GitEditError(f"Truncated payload for object {oid}.")
        payload = data[body_start:body_end]
        if data[body_end : body_end + 1] != b"\n":
            raise GitEditError(f"Missing trailing newline after object {oid}.")
        result[oid] = (obj_type, payload)
        pos = body_end + 1
    if len(result) != len(unique_oids):
        raise GitEditError("Incomplete output from git cat-file --batch.")
    return result


def _is_known_tty_editor(editor_cmd: str) -> bool:
    tokens = editor_cmd.strip().split()
    if not tokens:
        return False
    exe_name = Path(tokens[0]).name
    if exe_name in INTERACTIVE_EDITOR_NAMES:
        return True
    return exe_name == "emacs" and "-nw" in tokens[1:]


def _has_editor_override(ctx: RepoContext) -> bool:
    if (
        os.environ.get("GIT_EDITOR")
        or os.environ.get("VISUAL")
        or os.environ.get("EDITOR")
    ):
        return True
    cfg = _run_git(ctx, ["config", "--get", "core.editor"], check=False)
    return cfg.returncode == 0 and bool(cfg.stdout.strip())


def _launch_interactive_editor(ctx: RepoContext, initial_text: str) -> str:
    var_res = _run_git(ctx, ["var", "GIT_EDITOR"], check=False)
    if var_res.returncode != 0:
        err = var_res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to resolve GIT_EDITOR: {err}")
    editor_cmd = var_res.stdout.decode("utf-8", errors="surrogateescape").strip()
    if not editor_cmd:
        raise GitEditError("Resolved GIT_EDITOR is empty.")

    has_tty = sys.stdin.isatty() and sys.stdout.isatty()
    if not has_tty and (
        not _has_editor_override(ctx) or _is_known_tty_editor(editor_cmd)
    ):
        raise GitEditError(
            "Interactive editor requires a TTY unless a non-interactive "
            "GIT_EDITOR override is set."
        )

    tmp_path: Path | None = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="wb", prefix="git-edit-", suffix=".txt", delete=False
        ) as handle:
            tmp_path = Path(handle.name)
            handle.write(initial_text.encode("utf-8"))
        proc = subprocess.run(
            ["sh", "-c", f'{editor_cmd} "$1"', "sh", str(tmp_path)],
            check=False,
        )
        if proc.returncode != 0:
            raise GitEditError(f"Editor exited with non-zero status {proc.returncode}.")
        edited_bytes = tmp_path.read_bytes()
    finally:
        if tmp_path is not None and tmp_path.exists():
            tmp_path.unlink()

    if b"\x00" in edited_bytes:
        raise GitEditError("Edited commit message must not contain NUL bytes.")
    try:
        edited_text = edited_bytes.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise GitEditError("Edited commit message is not valid UTF-8.") from exc
    if not edited_text.strip():
        raise GitEditError("Edited commit message must not be empty or whitespace.")
    return edited_text


def _apply_person_edits(
    ident: PersonIdent,
    field_kind: str,
    *,
    identity: str | None,
    name: str | None,
    email: str | None,
    date_str: str | None,
    tz_str: str | None,
    charset: str,
) -> PersonIdent:
    if identity is not None:
        resolved_name, resolved_email = parse_identity(identity)
    else:
        resolved_name, resolved_email = name, email

    new_name = (
        _encode_for_commit(resolved_name, charset, f"{field_kind} name")
        if resolved_name is not None
        else ident.name
    )
    new_email = (
        _encode_for_commit(resolved_email, charset, f"{field_kind} email")
        if resolved_email is not None
        else ident.email
    )
    if resolved_name is not None and any(
        b in new_name for b in (b"<", b">", b"\r", b"\n")
    ):
        raise GitEditError(
            f"Encoded {field_kind} name contains forbidden delimiter bytes for {charset!r}."
        )
    if resolved_email is not None and any(
        b in new_email for b in (b"<", b">", b"\r", b"\n")
    ):
        raise GitEditError(
            f"Encoded {field_kind} email contains forbidden delimiter bytes for {charset!r}."
        )
    new_has_space = True if resolved_name is not None else ident.has_space_before_email

    if date_str is not None:
        new_epoch, new_tz = parse_git_timestamp(date_str)
    elif tz_str is not None:
        new_epoch, new_tz = ident.epoch, parse_timezone_offset(tz_str)
    else:
        new_epoch, new_tz = ident.epoch, ident.tz

    if (new_name, new_email, new_epoch, new_tz, new_has_space) == (
        ident.name,
        ident.email,
        ident.epoch,
        ident.tz,
        ident.has_space_before_email,
    ):
        return ident

    return PersonIdent(
        name=new_name,
        email=new_email,
        epoch=new_epoch,
        tz=new_tz,
        has_space_before_email=new_has_space,
    )


def _apply_message_edit(
    raw_msg: bytes,
    spec: EditSpec,
    charset: str,
) -> tuple[bytes, bool]:
    """Returns (new_message_bytes, pattern_matched)."""
    if spec.message_text is not None:
        return _encode_for_commit(spec.message_text, charset, "message"), False
    if spec.message_bytes is not None:
        if b"\x00" in spec.message_bytes:
            raise GitEditError("Commit message must not contain NUL bytes.")
        try:
            text = spec.message_bytes.decode("utf-8")
        except UnicodeDecodeError as exc:
            raise GitEditError("Input message file is not valid UTF-8.") from exc
        if not text.strip():
            raise GitEditError("Commit message must not be empty or whitespace-only.")
        return _encode_for_commit(text, charset, "message"), False
    if spec.replace_old is not None and spec.replace_new is not None:
        msg_str = _decode_for_commit(raw_msg, charset, "message")
        if spec.replace_old not in msg_str:
            return raw_msg, False
        updated = msg_str.replace(spec.replace_old, spec.replace_new)
        if not updated.strip():
            raise GitEditError(
                "Message replacement resulted in an empty or whitespace-only message."
            )
        return _encode_for_commit(updated, charset, "message"), True
    if spec.regex_pattern is not None and spec.regex_replacement is not None:
        msg_str = _decode_for_commit(raw_msg, charset, "message")
        try:
            updated, count = spec.regex_pattern.subn(spec.regex_replacement, msg_str)
        except (re.error, IndexError) as exc:
            raise GitEditError(f"Regex replacement failed: {exc}") from exc
        if count == 0:
            return raw_msg, False
        if not updated.strip():
            raise GitEditError(
                "Regex replacement resulted in an empty or whitespace-only message."
            )
        return _encode_for_commit(updated, charset, "message"), True
    raise GitEditError("Missing message edit specification.")


def _validate_edit_spec_conflicts(spec: EditSpec) -> None:
    if not spec.has_any_edit():
        raise GitEditError("At least one metadata edit option is required.")
    if spec.author_identity is not None and (
        spec.author_name is not None or spec.author_email is not None
    ):
        raise GitEditError(
            "--author cannot be combined with --author-name or --author-email."
        )
    if spec.author_date is not None and spec.author_tz is not None:
        raise GitEditError(
            "--author-date already includes a timezone offset and cannot be "
            "combined with --author-tz."
        )
    if spec.committer_identity is not None and (
        spec.committer_name is not None or spec.committer_email is not None
    ):
        raise GitEditError(
            "--committer cannot be combined with --committer-name or --committer-email."
        )
    if spec.committer_date is not None and spec.committer_tz is not None:
        raise GitEditError(
            "--committer-date already includes a timezone offset and cannot be "
            "combined with --committer-tz."
        )
    message_modes = (
        spec.message_text is not None,
        spec.message_bytes is not None,
        spec.edit_interactive,
        spec.replace_old is not None,
        spec.regex_pattern is not None,
    )
    if sum(1 for active in message_modes if active) > 1:
        raise GitEditError("At most one commit message edit mode may be specified.")


def _validate_edit_spec_upfront(spec: EditSpec, target_count: int) -> None:
    _validate_edit_spec_conflicts(spec)
    if spec.author_identity is not None:
        parse_identity(spec.author_identity)
    if spec.author_name is not None:
        validate_person_name(spec.author_name)
    if spec.author_email is not None:
        validate_person_email(spec.author_email)
    if spec.author_date is not None:
        parse_git_timestamp(spec.author_date)
    if spec.author_tz is not None:
        parse_timezone_offset(spec.author_tz)
    if spec.committer_identity is not None:
        parse_identity(spec.committer_identity)
    if spec.committer_name is not None:
        validate_person_name(spec.committer_name)
    if spec.committer_email is not None:
        validate_person_email(spec.committer_email)
    if spec.committer_date is not None:
        parse_git_timestamp(spec.committer_date)
    if spec.committer_tz is not None:
        parse_timezone_offset(spec.committer_tz)

    if (
        spec.message_text is not None
        or spec.message_bytes is not None
        or spec.edit_interactive
    ) and target_count > 1:
        raise GitEditError("-m, -F, and -e only support targeting a single commit.")
    if spec.message_text is not None:
        if "\x00" in spec.message_text:
            raise GitEditError("Commit message must not contain NUL bytes.")
        if not spec.message_text.strip():
            raise GitEditError("Commit message must not be empty or whitespace-only.")
    if spec.message_bytes is not None:
        if b"\x00" in spec.message_bytes:
            raise GitEditError("Commit message must not contain NUL bytes.")
        try:
            decoded = spec.message_bytes.decode("utf-8")
        except UnicodeDecodeError as exc:
            raise GitEditError("Input message file is not valid UTF-8.") from exc
        if not decoded.strip():
            raise GitEditError("Commit message must not be empty or whitespace-only.")
    if spec.replace_old is not None:
        if spec.replace_old == "":
            raise GitEditError("--replace OLD pattern must not be empty.")
        if "\x00" in spec.replace_old or (
            spec.replace_new is not None and "\x00" in spec.replace_new
        ):
            raise GitEditError("--replace arguments must not contain NUL bytes.")
    if spec.regex_pattern is not None and (
        "\x00" in spec.regex_pattern.pattern
        or (spec.regex_replacement is not None and "\x00" in spec.regex_replacement)
    ):
        raise GitEditError("--regex arguments must not contain NUL bytes.")


def _verify_ident_invariants(
    old_ident: PersonIdent,
    new_ident: PersonIdent,
    prefix: str,
    allowed_fields: frozenset[str],
    old_oid: str,
) -> None:
    side_fields = {
        f"{prefix}.name",
        f"{prefix}.email",
        f"{prefix}.epoch",
        f"{prefix}.tz",
    }
    if not (allowed_fields & side_fields):
        if new_ident.serialize() != old_ident.serialize():
            raise GitEditError(
                f"Invariant violation on {old_oid}: {prefix} unexpectedly modified."
            )
        return
    if f"{prefix}.name" not in allowed_fields and (
        new_ident.name != old_ident.name
        or new_ident.has_space_before_email != old_ident.has_space_before_email
    ):
        raise GitEditError(
            f"Invariant violation on {old_oid}: {prefix} name unexpectedly modified."
        )
    if f"{prefix}.email" not in allowed_fields and new_ident.email != old_ident.email:
        raise GitEditError(
            f"Invariant violation on {old_oid}: {prefix} email unexpectedly modified."
        )
    if f"{prefix}.epoch" not in allowed_fields and new_ident.epoch != old_ident.epoch:
        raise GitEditError(
            f"Invariant violation on {old_oid}: {prefix} epoch unexpectedly modified."
        )
    if f"{prefix}.tz" not in allowed_fields and new_ident.tz != old_ident.tz:
        raise GitEditError(
            f"Invariant violation on {old_oid}: {prefix} tz unexpectedly modified."
        )


def _verify_rewrite_invariants(
    oid_map: dict[str, str],
    original_commits: dict[str, bytes],
    rewritten_commits: dict[str, bytes],
    target_set: set[str],
    allowed_fields: frozenset[str],
    strip_signatures: bool,
    rewrite_tags: bool,
    object_format: ObjectFormat,
    rewritten_tags: dict[str, bytes] | None = None,
    notes_tree_objects: dict[str, bytes] | None = None,
    notes_commit_map: dict[str, str] | None = None,
    original_notes_commits: dict[str, bytes] | None = None,
    notes_commit_objects: dict[str, bytes] | None = None,
) -> None:
    for old_oid, new_oid in oid_map.items():
        old_raw = original_commits[old_oid]
        new_raw = rewritten_commits[new_oid]
        if _compute_object_oid("commit", new_raw, object_format) != new_oid:
            raise GitEditError(f"Self-check OID mismatch for {new_oid}.")
        old_c = parse_commit(old_raw)
        new_c = parse_commit(new_raw)
        if serialize_commit(new_c) != new_raw:
            raise GitEditError(f"Non-lossless commit serialization for {new_oid}.")
        if new_c.tree != old_c.tree:
            raise GitEditError(f"Tree OID changed for commit {old_oid}.")
        expected_parents = tuple(oid_map.get(p, p) for p in old_c.parents)
        if new_c.parents != expected_parents:
            raise GitEditError(f"Parent mismatch for commit {old_oid}.")
        if new_c.message == old_c.message and (
            new_c.has_body_separator != old_c.has_body_separator
        ):
            raise GitEditError(f"Body separator mismatch on {old_oid}.")

        is_target = old_oid in target_set
        if not is_target:
            if new_c.author.serialize() != old_c.author.serialize():
                raise GitEditError(
                    f"Descendant {old_oid} author unexpectedly modified."
                )
            if new_c.committer.serialize() != old_c.committer.serialize():
                raise GitEditError(
                    f"Descendant {old_oid} committer unexpectedly modified."
                )
            if (
                new_c.message != old_c.message
                or new_c.has_body_separator != old_c.has_body_separator
            ):
                raise GitEditError(
                    f"Descendant {old_oid} message unexpectedly modified."
                )
        else:
            _verify_ident_invariants(
                old_c.author, new_c.author, "author", allowed_fields, old_oid
            )
            _verify_ident_invariants(
                old_c.committer,
                new_c.committer,
                "committer",
                allowed_fields,
                old_oid,
            )
            if "message" not in allowed_fields and (
                new_c.message != old_c.message
                or new_c.has_body_separator != old_c.has_body_separator
            ):
                raise GitEditError(
                    f"Invariant violation on {old_oid}: message unexpectedly modified."
                )

        old_filtered = [
            e
            for e in old_c.extra_headers
            if not (strip_signatures and e.key in SIGNATURE_HEADERS)
        ]
        new_filtered = list(new_c.extra_headers)
        if len(old_filtered) != len(new_filtered):
            raise GitEditError(f"Extra header count mismatch on {old_oid}.")
        for oe, ne in zip(old_filtered, new_filtered):
            if oe.key != ne.key:
                raise GitEditError(f"Extra header key mismatch on {old_oid}.")
            if oe.key == b"mergetag":
                old_mt = parse_tag(oe.value)
                new_mt = parse_tag(ne.value)
                if serialize_tag(new_mt) != ne.value:
                    raise GitEditError(
                        f"Non-lossless mergetag serialization on {old_oid}."
                    )
                if (
                    new_mt.object_type != old_mt.object_type
                    or new_mt.tag != old_mt.tag
                    or new_mt.has_body_separator != old_mt.has_body_separator
                ):
                    raise GitEditError(f"mergetag metadata mismatch on {old_oid}.")
                if (old_mt.tagger is None) != (new_mt.tagger is None) or (
                    old_mt.tagger is not None
                    and new_mt.tagger is not None
                    and old_mt.tagger.serialize() != new_mt.tagger.serialize()
                ):
                    raise GitEditError(
                        f"mergetag tagger unexpectedly modified on {old_oid}."
                    )
                if old_mt.object_type == "commit":
                    expected_mt_oid = oid_map.get(old_mt.object_oid, old_mt.object_oid)
                else:
                    expected_mt_oid = old_mt.object_oid
                if new_mt.object_oid != expected_mt_oid:
                    raise GitEditError(
                        f"mergetag target OID mismatch on {old_oid}: "
                        f"got {new_mt.object_oid}, expected {expected_mt_oid}."
                    )
                if new_mt.object_oid == old_mt.object_oid:
                    if ne.value != oe.value:
                        raise GitEditError(f"Untouched mergetag modified on {old_oid}.")
                else:
                    if not rewrite_tags:
                        raise GitEditError(
                            f"mergetag modified without --rewrite-tags on {old_oid}."
                        )
                    if _has_tag_signature(old_mt) and not strip_signatures:
                        raise GitEditError(
                            f"Signed mergetag modified without --strip-signatures "
                            f"on {old_oid}."
                        )
                    expected_mt = (
                        _strip_tag_signature(old_mt) if strip_signatures else old_mt
                    )
                    if (
                        new_mt.extra_headers != expected_mt.extra_headers
                        or new_mt.message != expected_mt.message
                    ):
                        raise GitEditError(f"mergetag payload mismatch on {old_oid}.")
                continue
            if oe.value != ne.value:
                raise GitEditError(
                    f"Extra header {oe.key!r} unexpectedly modified on {old_oid}."
                )

    for new_tag_oid, new_tag_raw in (rewritten_tags or {}).items():
        if _compute_object_oid("tag", new_tag_raw, object_format) != new_tag_oid:
            raise GitEditError(f"Self-check tag OID mismatch for {new_tag_oid}.")
        parsed_tag = parse_tag(new_tag_raw)
        if serialize_tag(parsed_tag) != new_tag_raw:
            raise GitEditError(f"Non-lossless tag serialization for {new_tag_oid}.")

    for tree_oid, tree_raw in (notes_tree_objects or {}).items():
        if _compute_object_oid("tree", tree_raw, object_format) != tree_oid:
            raise GitEditError(f"Self-check tree OID mismatch for {tree_oid}.")

    if notes_commit_map and original_notes_commits and notes_commit_objects:
        for old_nc_oid, new_nc_oid in notes_commit_map.items():
            old_nc_raw = original_notes_commits[old_nc_oid]
            new_nc_raw = notes_commit_objects[new_nc_oid]
            if _compute_object_oid("commit", new_nc_raw, object_format) != new_nc_oid:
                raise GitEditError(
                    f"Self-check notes commit OID mismatch for {new_nc_oid}."
                )
            old_nc = parse_commit(old_nc_raw)
            new_nc = parse_commit(new_nc_raw)
            if serialize_commit(new_nc) != new_nc_raw:
                raise GitEditError(
                    f"Non-lossless notes commit serialization for {new_nc_oid}."
                )
            expected_headers = tuple(
                e
                for e in old_nc.extra_headers
                if not (strip_signatures and e.key in SIGNATURE_HEADERS)
            )
            if (
                new_nc.parents != old_nc.parents
                or new_nc.author.serialize() != old_nc.author.serialize()
                or new_nc.committer.serialize() != old_nc.committer.serialize()
                or new_nc.extra_headers != expected_headers
                or new_nc.message != old_nc.message
                or new_nc.has_body_separator != old_nc.has_body_separator
            ):
                raise GitEditError(f"Notes commit metadata mismatch on {old_nc_oid}.")


def _tree_sort_key(item: tuple[bytes, bytes, str]) -> bytes:
    mode, name, _ = item
    return name + b"/" if mode == b"40000" else name


def _serialize_tree(entries: Sequence[tuple[bytes, bytes, str]]) -> bytes:
    sorted_entries = sorted(entries, key=_tree_sort_key)
    chunks: list[bytes] = []
    for mode, name, oid_hex in sorted_entries:
        chunks.append(mode + b" " + name + b"\x00" + bytes.fromhex(oid_hex))
    return b"".join(chunks)


def _is_hex_bytes(segment: bytes) -> bool:
    if not segment:
        return False
    try:
        text = segment.decode("ascii")
    except UnicodeDecodeError:
        return False
    return HEX_OID_PATTERN.fullmatch(text) is not None


def _read_notes_tree(
    ctx: RepoContext,
    root_tree_oid: str,
    expected_hex_len: int,
) -> tuple[
    set[str],
    list[tuple[tuple[bytes, ...], bytes, str, str]],
    list[tuple[tuple[bytes, ...], bytes, str]],
]:
    res = _run_git(
        ctx,
        ["ls-tree", "-r", "-t", "-z", root_tree_oid],
        check=False,
    )
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to list notes tree {root_tree_oid}: {err}")

    existing_tree_oids: set[str] = {root_tree_oid}
    note_entries: list[tuple[tuple[bytes, ...], bytes, str, str]] = []
    non_note_entries: list[tuple[tuple[bytes, ...], bytes, str]] = []
    for record in res.stdout.split(b"\x00"):
        if not record:
            continue
        meta, sep, path_bytes = record.partition(b"\t")
        if not sep:
            raise GitEditError(f"Malformed git ls-tree record: {record!r}")
        parts = meta.split(b" ")
        if len(parts) != 3:
            raise GitEditError(f"Malformed git ls-tree metadata: {meta!r}")
        raw_mode, obj_type_bytes, oid_bytes = parts
        oid_str = _validate_hex_oid(oid_bytes, "notes tree entry")
        if obj_type_bytes == b"tree":
            existing_tree_oids.add(oid_str)
            continue
        mode = raw_mode.lstrip(b"0") or b"0"
        segs = tuple(path_bytes.split(b"/"))
        if sum(len(s) for s in segs) == expected_hex_len and all(
            _is_hex_bytes(s) for s in segs
        ):
            canonical = b"".join(segs).decode("ascii")
            note_entries.append((segs, mode, oid_str, canonical))
        else:
            non_note_entries.append((segs, mode, oid_str))

    return existing_tree_oids, note_entries, non_note_entries


def _plan_notes_rewrites(
    ctx: RepoContext,
    note_refs: Sequence[RefEntry],
    rewritten_oid_map: dict[str, str],
    rewrite_notes: bool,
    strip_signatures: bool,
) -> tuple[
    dict[str, bytes],
    dict[str, bytes],
    dict[str, str],
    dict[str, bytes],
    list[RefUpdate],
]:
    notes_tree_objects: dict[str, bytes] = {}
    notes_commit_objects: dict[str, bytes] = {}
    notes_commit_map: dict[str, str] = {}
    original_notes_commits: dict[str, bytes] = {}
    notes_ref_updates: list[RefUpdate] = []

    if not note_refs or not rewritten_oid_map:
        return (
            notes_tree_objects,
            notes_commit_objects,
            notes_commit_map,
            original_notes_commits,
            notes_ref_updates,
        )

    for entry in note_refs:
        if entry.obj_type != "commit":
            raise GitEditError(
                f"Unsupported object type {entry.obj_type!r} for notes ref "
                f"{entry.refname}."
            )

    expected_hex_len = 64 if ctx.object_format == "sha256" else 40
    unique_nc_oids = list(dict.fromkeys(e.obj_oid for e in note_refs))
    nc_batch = _cat_file_batch(ctx, unique_nc_oids)
    parsed_nc: dict[str, RawCommit] = {}
    for nc_oid in unique_nc_oids:
        obj_type, payload = nc_batch[nc_oid]
        if obj_type != "commit":
            raise GitEditError(
                f"Expected commit object for notes {nc_oid}, got {obj_type}."
            )
        original_notes_commits[nc_oid] = payload
        parsed_nc[nc_oid] = parse_commit(payload)

    parsed_tree_cache: dict[
        str,
        tuple[
            set[str],
            list[tuple[tuple[bytes, ...], bytes, str, str]],
            list[tuple[tuple[bytes, ...], bytes, str]],
        ],
    ] = {}

    for entry in note_refs:
        nc_oid = entry.obj_oid
        if nc_oid in notes_commit_map:
            notes_ref_updates.append(
                RefUpdate(
                    refname=entry.refname,
                    old_oid=nc_oid,
                    new_oid=notes_commit_map[nc_oid],
                )
            )
            continue

        notes_commit = parsed_nc[nc_oid]
        if notes_commit.tree not in parsed_tree_cache:
            parsed_tree_cache[notes_commit.tree] = _read_notes_tree(
                ctx, notes_commit.tree, expected_hex_len
            )
        existing_tree_oids, note_entries, non_note_entries = parsed_tree_cache[
            notes_commit.tree
        ]

        matched_notes = [item for item in note_entries if item[3] in rewritten_oid_map]
        if not matched_notes:
            continue

        if not rewrite_notes:
            sample_oid = matched_notes[0][3]
            raise GitEditError(
                f"Notes ref {entry.refname} contains a note for rewritten object "
                f"{sample_oid} (pass --rewrite-notes to update)."
            )

        if (
            any(h.key in SIGNATURE_HEADERS for h in notes_commit.extra_headers)
            and not strip_signatures
        ):
            raise GitEditError(
                f"Notes commit {nc_oid} on {entry.refname} carries a "
                "cryptographic signature (pass --strip-signatures to strip)."
            )

        final_paths: dict[tuple[bytes, ...], tuple[bytes, str]] = {}
        final_by_oid: dict[str, tuple[bytes, str]] = {}

        for segs, mode, child_oid in non_note_entries:
            final_paths[segs] = (mode, child_oid)

        for segs, mode, child_oid, canonical in note_entries:
            if canonical in rewritten_oid_map:
                continue
            final_paths[segs] = (mode, child_oid)
            final_by_oid[canonical] = (mode, child_oid)

        for old_segs, mode, child_oid, old_canonical in matched_notes:
            new_canonical = rewritten_oid_map[old_canonical]
            new_oid_bytes = new_canonical.encode("ascii")
            new_segs_list: list[bytes] = []
            pos = 0
            for seg in old_segs:
                width = len(seg)
                new_segs_list.append(new_oid_bytes[pos : pos + width])
                pos += width
            new_segs = tuple(new_segs_list)

            if new_canonical in final_by_oid:
                ex_mode, ex_oid = final_by_oid[new_canonical]
                if (ex_mode, ex_oid) != (mode, child_oid):
                    raise GitEditError(
                        f"Notes collision on {entry.refname} for {new_canonical}: "
                        f"existing {ex_oid} differs from {child_oid}."
                    )
            if new_segs in final_paths:
                ex_mode, ex_oid = final_paths[new_segs]
                if (ex_mode, ex_oid) != (mode, child_oid):
                    path_str = b"/".join(new_segs).decode("ascii", errors="replace")
                    raise GitEditError(
                        f"Notes path collision on {entry.refname} at {path_str}."
                    )
            final_paths[new_segs] = (mode, child_oid)
            final_by_oid[new_canonical] = (mode, child_oid)

        root_dir: dict[bytes, object] = {}
        for segs, leaf in final_paths.items():
            node: dict[bytes, object] = root_dir
            for dir_seg in segs[:-1]:
                existing = node.get(dir_seg)
                if existing is None:
                    sub: dict[bytes, object] = {}
                    node[dir_seg] = sub
                    node = sub
                elif isinstance(existing, dict):
                    node = existing
                else:
                    path_str = b"/".join(segs).decode("ascii", errors="replace")
                    raise GitEditError(
                        f"Notes tree collision on {entry.refname} at {path_str}: "
                        "directory conflicts with existing entry."
                    )
            leaf_name = segs[-1]
            if leaf_name in node:
                existing_leaf = node[leaf_name]
                if isinstance(existing_leaf, dict) or existing_leaf != leaf:
                    path_str = b"/".join(segs).decode("ascii", errors="replace")
                    raise GitEditError(
                        f"Notes tree collision on {entry.refname} at {path_str}."
                    )
            node[leaf_name] = leaf

        def _build_tree_bytes(
            dir_node: dict[bytes, object], known_tree_oids: set[str]
        ) -> str:
            tree_entries: list[tuple[bytes, bytes, str]] = []
            for name, val in dir_node.items():
                if isinstance(val, dict):
                    sub_oid = _build_tree_bytes(val, known_tree_oids)
                    tree_entries.append((b"40000", name, sub_oid))
                else:
                    mode, obj_oid = val  # type: ignore[misc]
                    tree_entries.append((mode, name, obj_oid))
            raw_tree = _serialize_tree(tree_entries)
            t_oid = _compute_object_oid("tree", raw_tree, ctx.object_format)
            if t_oid not in known_tree_oids:
                notes_tree_objects[t_oid] = raw_tree
            return t_oid

        new_root_tree_oid = _build_tree_bytes(root_dir, existing_tree_oids)
        new_extra = tuple(
            h
            for h in notes_commit.extra_headers
            if not (strip_signatures and h.key in SIGNATURE_HEADERS)
        )
        rebuilt_nc = RawCommit(
            tree=new_root_tree_oid,
            parents=notes_commit.parents,
            author=notes_commit.author,
            committer=notes_commit.committer,
            extra_headers=new_extra,
            message=notes_commit.message,
            has_body_separator=notes_commit.has_body_separator,
        )
        new_nc_raw = serialize_commit(rebuilt_nc)
        new_nc_oid = _compute_object_oid("commit", new_nc_raw, ctx.object_format)
        if new_nc_oid == nc_oid:
            continue
        notes_commit_map[nc_oid] = new_nc_oid
        notes_commit_objects[new_nc_oid] = new_nc_raw
        notes_ref_updates.append(
            RefUpdate(
                refname=entry.refname,
                old_oid=nc_oid,
                new_oid=new_nc_oid,
            )
        )

    return (
        notes_tree_objects,
        notes_commit_objects,
        notes_commit_map,
        original_notes_commits,
        notes_ref_updates,
    )


@dataclass(frozen=True)
class _RepoSnapshot:
    worktrees: tuple[WorktreeInfo, ...]
    branch_refs: tuple[RefEntry, ...]
    raw_tag_refs: tuple[RefEntry, ...]
    note_refs: tuple[RefEntry, ...]
    replace_refs: tuple[RefEntry, ...]
    cur_sym_head: str | None
    cur_detached_oid: str | None
    shallow_oids: frozenset[str]


def _capture_repo_snapshot(ctx: RepoContext, allow_dirty: bool) -> _RepoSnapshot:
    _check_in_progress_ops(ctx)
    worktrees = tuple(_discover_worktrees(ctx))
    _check_clean_worktree(ctx, worktrees, allow_dirty)
    _check_grafts(ctx)
    branch_refs = tuple(_list_refs(ctx, "refs/heads/"))
    raw_tag_refs = tuple(_list_refs(ctx, "refs/tags/"))
    note_refs = tuple(_list_refs(ctx, "refs/notes/"))
    replace_refs = tuple(_list_refs(ctx, "refs/replace/"))
    cur_sym_head, cur_detached_oid = _head_status(ctx)
    shallow_oids = frozenset(_read_shallow_oids(ctx))
    return _RepoSnapshot(
        worktrees=worktrees,
        branch_refs=branch_refs,
        raw_tag_refs=raw_tag_refs,
        note_refs=note_refs,
        replace_refs=replace_refs,
        cur_sym_head=cur_sym_head,
        cur_detached_oid=cur_detached_oid,
        shallow_oids=shallow_oids,
    )


def _plan_rewrites(
    ctx: RepoContext,
    spec: EditSpec,
    commits: Sequence[str],
    ranges: Sequence[str],
    roots: Sequence[str],
    use_all: bool,
    allow_dirty: bool,
    rewrite_tags: bool,
    rewrite_notes: bool,
    strip_signatures: bool,
) -> tuple[RewritePlan, bool]:
    """Executes Phase 1 in-memory planning and validation.

    Returns (plan, has_changes).
    """
    pre_snapshot = _capture_repo_snapshot(ctx, allow_dirty)
    worktrees = pre_snapshot.worktrees
    branch_refs = pre_snapshot.branch_refs
    note_refs = pre_snapshot.note_refs
    replace_refs = pre_snapshot.replace_refs
    cur_sym_head = pre_snapshot.cur_sym_head
    cur_detached_oid = pre_snapshot.cur_detached_oid
    shallow_oids = pre_snapshot.shallow_oids

    _check_no_symbolic_refs([*branch_refs, *pre_snapshot.raw_tag_refs, *note_refs])
    for sym_head in (cur_sym_head, *(wt.symbolic_ref for wt in worktrees)):
        if sym_head is not None and not sym_head.startswith("refs/heads/"):
            raise GitEditError(
                f"Symbolic HEAD -> {sym_head} outside refs/heads/ is not supported."
            )
    tag_refs = _peel_tag_refs(ctx, pre_snapshot.raw_tag_refs)

    branch_and_head_tips: list[str] = []
    seen_bh_tips: set[str] = set()

    def _add_bh_tip(oid: str) -> None:
        if oid and oid not in seen_bh_tips:
            seen_bh_tips.add(oid)
            branch_and_head_tips.append(oid)

    for entry in branch_refs:
        if entry.obj_type == "commit":
            _add_bh_tip(entry.obj_oid)
    if cur_sym_head is None and cur_detached_oid is not None:
        _add_bh_tip(cur_detached_oid)
    for wt in worktrees:
        if wt.symbolic_ref is None and wt.detached_oid is not None:
            _add_bh_tip(wt.detached_oid)

    all_tip_oids: list[str] = list(branch_and_head_tips)
    seen_all_tips: set[str] = set(seen_bh_tips)

    def _add_all_tip(oid: str) -> None:
        if oid and oid not in seen_all_tips:
            seen_all_tips.add(oid)
            all_tip_oids.append(oid)

    for entry in tag_refs:
        if entry.obj_type == "commit":
            _add_all_tip(entry.obj_oid)
        elif entry.obj_type == "tag" and entry.peeled_type == "commit":
            _add_all_tip(entry.peeled_oid)

    updatable_tip_oids = all_tip_oids if rewrite_tags else branch_and_head_tips
    target_oids = _resolve_target_commits(
        ctx, commits, ranges, roots, use_all, updatable_tip_oids
    )
    _validate_edit_spec_upfront(spec, len(target_oids))
    target_set = set(target_oids)

    if not all_tip_oids:
        raise GitEditError("Target commit is unreachable from any updatable ref.")

    branch_reachable_set: set[str] = set()
    if branch_and_head_tips:
        bh_stdin = ("\n".join(branch_and_head_tips) + "\n").encode("ascii")
        bh_res = _run_git(
            ctx, ["rev-list", "--stdin"], input_bytes=bh_stdin, check=False
        )
        if bh_res.returncode != 0:
            err = bh_res.stderr.decode("utf-8", errors="replace").strip()
            raise GitEditError(f"Failed to compute branch reachability: {err}")
        branch_reachable_set = {
            line.strip()
            for line in bh_res.stdout.decode("ascii").splitlines()
            if line.strip()
        }

    all_stdin = ("\n".join(all_tip_oids) + "\n").encode("ascii")
    rev_list_res = _run_git(
        ctx,
        ["rev-list", "--topo-order", "--reverse", "--parents", "--stdin"],
        input_bytes=all_stdin,
        check=False,
    )
    if rev_list_res.returncode != 0:
        err = rev_list_res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Failed to traverse commit graph: {err}")

    all_reachable_set: set[str] = set()
    affected_set: set[str] = set()
    affected_order: list[str] = []
    for line in rev_list_res.stdout.decode("ascii").splitlines():
        if not line.strip():
            continue
        parts = line.split(" ")
        oid = parts[0]
        parents = parts[1:]
        all_reachable_set.add(oid)
        if oid in target_set or any(p in affected_set for p in parents):
            affected_set.add(oid)
            affected_order.append(oid)

    completely_unreachable = target_set - all_reachable_set
    if completely_unreachable:
        sample = min(completely_unreachable)
        raise GitEditError(
            f"Target commit {sample} is not reachable from any updatable ref."
        )

    tag_only_targets = target_set - branch_reachable_set
    if tag_only_targets and not rewrite_tags:
        sample = min(tag_only_targets)
        raise GitEditError(
            f"Target commit {sample} is only reachable via tags "
            "(pass --rewrite-tags to update)."
        )

    if shallow_oids & affected_set:
        bad = min(shallow_oids & affected_set)
        raise GitEditError(
            f"Target rewrite set includes shallow boundary commit {bad}."
        )

    replace_oids: set[str] = set()
    for entry in replace_refs:
        if entry.refname.startswith("refs/replace/"):
            replace_oids.add(entry.refname[len("refs/replace/") :])
            if entry.obj_oid:
                replace_oids.add(entry.obj_oid)
    if replace_oids & affected_set:
        bad = min(replace_oids & affected_set)
        raise GitEditError(
            f"Target rewrite set includes replaced commit {bad} (refs/replace)."
        )

    raw_objects = _cat_file_batch(ctx, affected_order)
    original_commits: dict[str, bytes] = {}
    for oid in affected_order:
        obj_type, payload = raw_objects[oid]
        if obj_type != "commit":
            raise GitEditError(f"Expected commit object for {oid}, got {obj_type}.")
        original_commits[oid] = payload

    effective_spec = spec
    if spec.edit_interactive:
        target_oid = target_oids[0]
        raw_commit = parse_commit(original_commits[target_oid])
        charset = _commit_encoding(raw_commit)
        if spec.has_author_edit():
            _apply_person_edits(
                raw_commit.author,
                "author",
                identity=spec.author_identity,
                name=spec.author_name,
                email=spec.author_email,
                date_str=spec.author_date,
                tz_str=spec.author_tz,
                charset=charset,
            )
        if spec.has_committer_edit():
            _apply_person_edits(
                raw_commit.committer,
                "committer",
                identity=spec.committer_identity,
                name=spec.committer_name,
                email=spec.committer_email,
                date_str=spec.committer_date,
                tz_str=spec.committer_tz,
                charset=charset,
            )
        initial_text = _decode_for_commit(raw_commit.message, charset, "message")
        edited_text = _launch_interactive_editor(ctx, initial_text)
        if _capture_repo_snapshot(ctx, allow_dirty) != pre_snapshot:
            raise GitEditError("Repository state changed while the editor was open.")
        effective_spec = replace(
            spec,
            edit_interactive=False,
            message_text=edited_text,
        )

    oid_map: dict[str, str] = {}
    rewritten_commits: dict[str, bytes] = {}
    tag_oid_map: dict[str, str] = {}
    rewritten_tags: dict[str, bytes] = {}
    match_count = 0

    for oid in affected_order:
        old_raw = original_commits[oid]
        commit = parse_commit(old_raw)
        new_parents = tuple(oid_map.get(p, p) for p in commit.parents)
        parents_changed = new_parents != commit.parents

        new_author = commit.author
        new_committer = commit.committer
        new_message = commit.message
        meta_changed = False

        if oid in target_set:
            charset = _commit_encoding(commit)
            if effective_spec.has_author_edit():
                new_author = _apply_person_edits(
                    commit.author,
                    "author",
                    identity=effective_spec.author_identity,
                    name=effective_spec.author_name,
                    email=effective_spec.author_email,
                    date_str=effective_spec.author_date,
                    tz_str=effective_spec.author_tz,
                    charset=charset,
                )
            if effective_spec.has_committer_edit():
                new_committer = _apply_person_edits(
                    commit.committer,
                    "committer",
                    identity=effective_spec.committer_identity,
                    name=effective_spec.committer_name,
                    email=effective_spec.committer_email,
                    date_str=effective_spec.committer_date,
                    tz_str=effective_spec.committer_tz,
                    charset=charset,
                )
            if effective_spec.has_message_edit():
                new_message, matched = _apply_message_edit(
                    commit.message, effective_spec, charset
                )
                if matched:
                    match_count += 1
            meta_changed = (
                new_author.serialize() != commit.author.serialize()
                or new_committer.serialize() != commit.committer.serialize()
                or new_message != commit.message
            )

        new_extra: list[HeaderEntry] = []
        mergetag_changed = False
        for entry in commit.extra_headers:
            if entry.key == b"mergetag":
                mt = parse_tag(entry.value)
                if mt.object_type == "commit" and mt.object_oid in oid_map:
                    if not rewrite_tags:
                        raise GitEditError(
                            f"Commit {oid} contains a mergetag referencing "
                            f"rewritten commit {mt.object_oid} "
                            "(pass --rewrite-tags to update)."
                        )
                    if _has_tag_signature(mt) and not strip_signatures:
                        raise GitEditError(
                            f"Commit {oid} contains a signed mergetag "
                            f"referencing {mt.object_oid} "
                            "(pass --strip-signatures to strip)."
                        )
                    updated_mt = _strip_tag_signature(mt) if strip_signatures else mt
                    updated_mt = RawTag(
                        object_oid=oid_map[mt.object_oid],
                        object_type=updated_mt.object_type,
                        tag=updated_mt.tag,
                        tagger=updated_mt.tagger,
                        extra_headers=updated_mt.extra_headers,
                        message=updated_mt.message,
                        has_body_separator=updated_mt.has_body_separator,
                    )
                    new_extra.append(
                        HeaderEntry(key=b"mergetag", value=serialize_tag(updated_mt))
                    )
                    mergetag_changed = True
                elif mt.object_type == "tag":
                    peel_res = _run_git(
                        ctx,
                        [
                            "rev-parse",
                            "--verify",
                            "-q",
                            f"{mt.object_oid}^{{commit}}",
                        ],
                        check=False,
                    )
                    if (
                        peel_res.returncode == 0
                        and peel_res.stdout.decode("ascii").strip() in oid_map
                    ):
                        raise GitEditError(
                            f"Commit {oid} contains a nested tag-of-tag mergetag "
                            "referencing a rewritten commit (not supported)."
                        )
                    new_extra.append(entry)
                else:
                    new_extra.append(entry)
            else:
                new_extra.append(entry)

        if not (parents_changed or meta_changed or mergetag_changed):
            continue

        if oid not in branch_reachable_set and not rewrite_tags:
            raise GitEditError(
                f"Affected descendant commit {oid} is only reachable via tags "
                "(pass --rewrite-tags to update)."
            )

        if any(e.key in SIGNATURE_HEADERS for e in new_extra):
            if not strip_signatures:
                raise GitEditError(
                    f"Commit {oid} carries a cryptographic signature "
                    "(pass --strip-signatures to strip)."
                )
            new_extra = [e for e in new_extra if e.key not in SIGNATURE_HEADERS]

        has_body_separator = commit.has_body_separator or bool(new_message)
        rebuilt = RawCommit(
            tree=commit.tree,
            parents=new_parents,
            author=new_author,
            committer=new_committer,
            extra_headers=tuple(new_extra),
            message=new_message,
            has_body_separator=has_body_separator,
        )
        new_raw = serialize_commit(rebuilt)
        if new_raw == old_raw and not parents_changed:
            continue
        new_oid = _compute_object_oid("commit", new_raw, ctx.object_format)
        if new_oid == oid:
            continue
        oid_map[oid] = new_oid
        rewritten_commits[new_oid] = new_raw

    if (
        effective_spec.replace_old is not None
        or effective_spec.regex_pattern is not None
    ) and match_count == 0:
        raise GitEditError("Pattern matched zero target commits.")

    if not oid_map:
        empty_plan = RewritePlan(
            oid_map={},
            rewritten_commits={},
            tag_oid_map={},
            rewritten_tags={},
            ref_updates=(),
        )
        return empty_plan, False

    for wt in worktrees:
        if (
            not _is_current_worktree(ctx, wt)
            and wt.symbolic_ref is None
            and wt.detached_oid is not None
            and wt.detached_oid in oid_map
        ):
            raise GitEditError(
                f"Linked worktree {wt.path} has a detached HEAD "
                f"({wt.detached_oid}) affected by this rewrite; "
                "re-attach or run from that worktree."
            )

    tag_ref_updates = _plan_tag_rewrites(
        ctx=ctx,
        tag_refs=tag_refs,
        oid_map=oid_map,
        tag_oid_map=tag_oid_map,
        rewritten_tags=rewritten_tags,
        rewrite_tags=rewrite_tags,
        strip_signatures=strip_signatures,
    )

    rewritten_all_oids = {**oid_map, **tag_oid_map}
    (
        notes_tree_objects,
        notes_commit_objects,
        notes_commit_map,
        original_notes_commits,
        notes_ref_updates,
    ) = _plan_notes_rewrites(
        ctx=ctx,
        note_refs=note_refs,
        rewritten_oid_map=rewritten_all_oids,
        rewrite_notes=rewrite_notes,
        strip_signatures=strip_signatures,
    )

    _verify_rewrite_invariants(
        oid_map=oid_map,
        original_commits=original_commits,
        rewritten_commits=rewritten_commits,
        target_set=target_set,
        allowed_fields=effective_spec.modified_fields(),
        strip_signatures=strip_signatures,
        rewrite_tags=rewrite_tags,
        object_format=ctx.object_format,
        rewritten_tags=rewritten_tags,
        notes_tree_objects=notes_tree_objects,
        notes_commit_map=notes_commit_map,
        original_notes_commits=original_notes_commits,
        notes_commit_objects=notes_commit_objects,
    )

    ref_updates: list[RefUpdate] = []
    for entry in branch_refs:
        if entry.obj_type == "commit" and entry.obj_oid in oid_map:
            ref_updates.append(
                RefUpdate(
                    refname=entry.refname,
                    old_oid=entry.obj_oid,
                    new_oid=oid_map[entry.obj_oid],
                )
            )
    ref_updates.extend(tag_ref_updates)
    ref_updates.extend(notes_ref_updates)

    if (
        cur_sym_head is None
        and cur_detached_oid is not None
        and cur_detached_oid in oid_map
    ):
        ref_updates.append(
            RefUpdate(
                refname="HEAD",
                old_oid=cur_detached_oid,
                new_oid=oid_map[cur_detached_oid],
                no_deref=True,
            )
        )

    plan = RewritePlan(
        oid_map=oid_map,
        rewritten_commits=rewritten_commits,
        tag_oid_map=tag_oid_map,
        rewritten_tags=rewritten_tags,
        ref_updates=tuple(ref_updates),
        notes_tree_objects=notes_tree_objects,
        notes_commit_objects=notes_commit_objects,
        notes_commit_map=notes_commit_map,
    )
    return plan, True


def _plan_tag_rewrites(
    ctx: RepoContext,
    tag_refs: Sequence[RefEntry],
    oid_map: dict[str, str],
    tag_oid_map: dict[str, str],
    rewritten_tags: dict[str, bytes],
    rewrite_tags: bool,
    strip_signatures: bool,
) -> list[RefUpdate]:
    tag_ref_updates: list[RefUpdate] = []

    annotated_oids = [entry.obj_oid for entry in tag_refs if entry.obj_type == "tag"]
    fetched_batch = _cat_file_batch(ctx, annotated_oids)
    parsed_tags: dict[str, RawTag] = {}
    for oid, (obj_type, payload) in fetched_batch.items():
        if obj_type != "tag":
            raise GitEditError(f"Expected tag object for {oid}, got {obj_type}.")
        parsed_tags[oid] = parse_tag(payload)

    for entry in tag_refs:
        if entry.obj_type == "commit":
            if entry.obj_oid in oid_map:
                if not rewrite_tags:
                    raise GitEditError(
                        f"Tag {entry.refname} references rewritten commit "
                        f"{entry.obj_oid} (pass --rewrite-tags to update)."
                    )
                tag_ref_updates.append(
                    RefUpdate(
                        refname=entry.refname,
                        old_oid=entry.obj_oid,
                        new_oid=oid_map[entry.obj_oid],
                    )
                )
        elif entry.obj_type == "tag":
            orig_tag = parsed_tags[entry.obj_oid]
            if orig_tag.object_type == "tag":
                if entry.peeled_type == "commit" and entry.peeled_oid in oid_map:
                    raise GitEditError(
                        f"Nested tag-of-tag {entry.refname} referencing "
                        f"rewritten commit {entry.peeled_oid} is not supported."
                    )
                continue
            if orig_tag.object_type != "commit" or orig_tag.object_oid not in oid_map:
                continue
            if not rewrite_tags:
                raise GitEditError(
                    f"Annotated tag {entry.refname} references rewritten commit "
                    f"{orig_tag.object_oid} (pass --rewrite-tags to update)."
                )
            if entry.obj_oid in tag_oid_map:
                new_tag_oid = tag_oid_map[entry.obj_oid]
            else:
                if _has_tag_signature(orig_tag) and not strip_signatures:
                    raise GitEditError(
                        f"Signed annotated tag {entry.refname} "
                        f"({entry.obj_oid}) cannot be rewritten without "
                        "--strip-signatures."
                    )
                base_tag = (
                    _strip_tag_signature(orig_tag) if strip_signatures else orig_tag
                )
                updated_tag = RawTag(
                    object_oid=oid_map[orig_tag.object_oid],
                    object_type="commit",
                    tag=base_tag.tag,
                    tagger=base_tag.tagger,
                    extra_headers=base_tag.extra_headers,
                    message=base_tag.message,
                    has_body_separator=base_tag.has_body_separator,
                )
                new_tag_raw = serialize_tag(updated_tag)
                new_tag_oid = _compute_object_oid("tag", new_tag_raw, ctx.object_format)
                tag_oid_map[entry.obj_oid] = new_tag_oid
                rewritten_tags[new_tag_oid] = new_tag_raw
            tag_ref_updates.append(
                RefUpdate(
                    refname=entry.refname,
                    old_oid=entry.obj_oid,
                    new_oid=new_tag_oid,
                )
            )

    return tag_ref_updates


def _write_objects_batch(
    ctx: RepoContext,
    obj_type: Literal["tree", "commit", "tag"],
    objects: dict[str, bytes],
) -> None:
    if not objects:
        return
    items = list(objects.items())
    with tempfile.TemporaryDirectory(prefix="git-edit-objs-") as tmp_dir:
        tmp_root = Path(tmp_dir)
        for idx, (_, raw_bytes) in enumerate(items):
            (tmp_root / str(idx)).write_bytes(raw_bytes)
        stdin_paths = ("\n".join(str(idx) for idx in range(len(items))) + "\n").encode(
            "ascii"
        )
        res = _run_git(
            ctx,
            [
                f"--git-dir={ctx.git_dir}",
                "-C",
                tmp_dir,
                "hash-object",
                "-t",
                obj_type,
                "-w",
                "--no-filters",
                "--stdin-paths",
            ],
            input_bytes=stdin_paths,
            check=False,
        )
    if res.returncode != 0:
        err = res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"git hash-object failed for {obj_type}: {err}")
    written_oids = [
        line.strip() for line in res.stdout.decode("ascii").splitlines() if line.strip()
    ]
    if len(written_oids) != len(items):
        raise GitEditError(
            f"git hash-object returned {len(written_oids)} OID(s) for "
            f"{len(items)} {obj_type} object(s)."
        )
    for (expected_oid, _), written_oid in zip(items, written_oids):
        if written_oid != expected_oid:
            raise GitEditError(
                f"Written {obj_type} OID {written_oid} != computed {expected_oid}."
            )


def _write_objects_and_commit_refs(
    ctx: RepoContext, plan: RewritePlan, reflog_message: str
) -> None:
    _write_objects_batch(ctx, "tree", plan.notes_tree_objects)
    all_commits = {**plan.rewritten_commits, **plan.notes_commit_objects}
    _write_objects_batch(ctx, "commit", all_commits)
    _write_objects_batch(ctx, "tag", plan.rewritten_tags)

    if not plan.ref_updates:
        return

    tx_parts: list[str] = ["start\x00"]
    for ref_up in plan.ref_updates:
        if not ref_up.no_deref:
            tx_parts.append(
                f"update {ref_up.refname}\x00{ref_up.new_oid}\x00{ref_up.old_oid}\x00"
            )
    for ref_up in plan.ref_updates:
        if ref_up.no_deref:
            tx_parts.append("option no-deref\x00")
            tx_parts.append(
                f"update {ref_up.refname}\x00{ref_up.new_oid}\x00{ref_up.old_oid}\x00"
            )
    tx_parts.append("prepare\x00commit\x00")
    tx_payload = "".join(tx_parts).encode("utf-8", errors="surrogateescape")

    ref_res = _run_git(
        ctx,
        ["update-ref", "-m", reflog_message, "-z", "--stdin"],
        input_bytes=tx_payload,
        check=False,
    )
    if ref_res.returncode != 0:
        err = ref_res.stderr.decode("utf-8", errors="replace").strip()
        raise GitEditError(f"Atomic ref update transaction failed: {err}")


class _StoreOnceAction(argparse.Action):
    """Argparse action rejecting duplicate option specifications."""

    def __call__(
        self,
        parser: argparse.ArgumentParser,
        namespace: argparse.Namespace,
        values: str | Sequence[str] | None,
        option_string: str | None = None,
    ) -> None:
        if getattr(namespace, self.dest, None) is not None:
            raise argparse.ArgumentError(self, "cannot be specified more than once")
        setattr(namespace, self.dest, values)


def _build_parser() -> argparse.ArgumentParser:
    parser = _create_argument_parser(
        prog="git-edit",
        description="Edit one or more metadata fields across Git commits.",
        allow_abbrev=False,
    )

    author_grp = parser.add_argument_group("Author metadata")
    author_grp.add_argument(
        "--author",
        dest="author_identity",
        action=_StoreOnceAction,
        metavar="'NAME <EMAIL>'",
        help="New author identity ('Name <email>').",
    )
    author_grp.add_argument(
        "--author-name",
        action=_StoreOnceAction,
        metavar="NAME",
        help="New author name.",
    )
    author_grp.add_argument(
        "--author-email",
        action=_StoreOnceAction,
        metavar="EMAIL",
        help="New author email.",
    )
    author_grp.add_argument(
        "--author-date",
        action=_StoreOnceAction,
        metavar="DATETIME",
        help="New author timestamp (ISO-8601 with tz or '<epoch> <tz>').",
    )
    author_grp.add_argument(
        "--author-tz",
        action=_StoreOnceAction,
        metavar="TZ",
        help="New author timezone offset (preserving UTC epoch).",
    )

    committer_grp = parser.add_argument_group("Committer metadata")
    committer_grp.add_argument(
        "--committer",
        dest="committer_identity",
        action=_StoreOnceAction,
        metavar="'NAME <EMAIL>'",
        help="New committer identity ('Name <email>').",
    )
    committer_grp.add_argument(
        "--committer-name",
        action=_StoreOnceAction,
        metavar="NAME",
        help="New committer name.",
    )
    committer_grp.add_argument(
        "--committer-email",
        action=_StoreOnceAction,
        metavar="EMAIL",
        help="New committer email.",
    )
    committer_grp.add_argument(
        "--committer-date",
        action=_StoreOnceAction,
        metavar="DATETIME",
        help="New committer timestamp (ISO-8601 with tz or '<epoch> <tz>').",
    )
    committer_grp.add_argument(
        "--committer-tz",
        action=_StoreOnceAction,
        metavar="TZ",
        help="New committer timezone offset (preserving UTC epoch).",
    )

    msg_section = parser.add_argument_group("Commit message")
    msg_group = msg_section.add_mutually_exclusive_group()
    msg_group.add_argument(
        "-m",
        "--message",
        dest="msg_text",
        action=_StoreOnceAction,
        metavar="TEXT",
        help="New commit message (single commit only).",
    )
    msg_group.add_argument(
        "-F",
        "--file",
        dest="msg_file",
        action=_StoreOnceAction,
        metavar="PATH",
        help="Read new commit message from PATH ('-' for stdin; single commit only).",
    )
    msg_group.add_argument(
        "-e",
        "--edit",
        dest="msg_edit",
        action="store_true",
        help="Edit single commit message in GIT_EDITOR.",
    )
    msg_group.add_argument(
        "--replace",
        nargs=2,
        action=_StoreOnceAction,
        metavar=("OLD", "NEW"),
        help="Literal string replacement across targeted commit messages.",
    )
    msg_group.add_argument(
        "--regex",
        nargs=2,
        action=_StoreOnceAction,
        metavar=("PATTERN", "REPLACEMENT"),
        help="Regex replacement across targeted commit messages.",
    )

    sel_grp = parser.add_argument_group("Target commit selectors")
    sel_grp.add_argument(
        "-c",
        "--commit",
        action="append",
        default=[],
        metavar="REV",
        help="Target specific commit revision (repeatable).",
    )
    sel_grp.add_argument(
        "-r",
        "--range",
        action="append",
        default=[],
        metavar="START..END",
        help="Target two-dot commit range (repeatable).",
    )
    sel_grp.add_argument(
        "--root",
        action="append",
        default=[],
        metavar="REV",
        help="Target root/ancestor closure reachable from REV (repeatable).",
    )
    sel_grp.add_argument(
        "--all",
        action="store_true",
        help="Target all commits reachable from updatable refs.",
    )

    opt_grp = parser.add_argument_group("Repository and safety options")
    opt_grp.add_argument(
        "-C",
        dest="repo_paths",
        action="append",
        default=None,
        metavar="PATH",
        help="Run as if started in PATH.",
    )
    opt_grp.add_argument(
        "-n",
        "--dry-run",
        action="store_true",
        help="Compute and print planned changes without writing Git objects.",
    )
    opt_grp.add_argument(
        "--allow-dirty",
        action="store_true",
        help="Allow running with uncommitted tracked changes.",
    )
    opt_grp.add_argument(
        "--rewrite-tags",
        action="store_true",
        help="Rewrite tags and mergetags referencing rewritten commits.",
    )
    opt_grp.add_argument(
        "--rewrite-notes",
        action="store_true",
        help="Rewrite git notes referencing rewritten commits or tags.",
    )
    opt_grp.add_argument(
        "--strip-signatures",
        action="store_true",
        help="Strip cryptographic signatures from rewritten commits and tags.",
    )

    return parser


def _resolve_cli_repo_path(
    repo_paths: Sequence[str] | None,
) -> tuple[Path, bool]:
    if not repo_paths:
        return Path.cwd().resolve(), False
    resolved = [Path(p).resolve() for p in repo_paths]
    first = resolved[0]
    for other in resolved[1:]:
        if other != first:
            raise GitEditError(
                f"Conflicting -C repository paths specified: {first} vs {other}"
            )
    return first, True


def _build_edit_spec(ns: argparse.Namespace) -> EditSpec:
    base_spec = EditSpec(
        author_identity=ns.author_identity,
        author_name=ns.author_name,
        author_email=ns.author_email,
        author_date=ns.author_date,
        author_tz=ns.author_tz,
        committer_identity=ns.committer_identity,
        committer_name=ns.committer_name,
        committer_email=ns.committer_email,
        committer_date=ns.committer_date,
        committer_tz=ns.committer_tz,
        edit_interactive=bool(ns.msg_edit),
    )
    # Fail fast on missing or conflicting options before reading -F stdin.
    _validate_edit_spec_conflicts(
        replace(
            base_spec,
            message_text="" if ns.msg_text is not None else None,
            message_bytes=b"" if ns.msg_file is not None else None,
            replace_old=ns.replace[0] if ns.replace is not None else None,
            replace_new=ns.replace[1] if ns.replace is not None else None,
            regex_pattern=(re.compile("") if ns.regex is not None else None),
            regex_replacement=ns.regex[1] if ns.regex is not None else None,
        )
    )

    message_text: str | None = None
    message_bytes: bytes | None = None
    replace_old: str | None = None
    replace_new: str | None = None
    regex_pattern: re.Pattern[str] | None = None
    regex_replacement: str | None = None

    if ns.msg_text is not None:
        text: str = ns.msg_text
        if "\x00" in text:
            raise GitEditError("Commit message must not contain NUL bytes.")
        if not text.strip():
            raise GitEditError("Commit message must not be empty or whitespace-only.")
        if not text.endswith("\n"):
            text += "\n"
        message_text = text
    elif ns.msg_file is not None:
        if ns.msg_file == "-":
            raw_bytes = sys.stdin.buffer.read()
        else:
            file_path = Path(ns.msg_file)
            if not file_path.is_file():
                raise GitEditError(f"Message file not found: {file_path}")
            raw_bytes = file_path.read_bytes()
        if b"\x00" in raw_bytes:
            raise GitEditError("Commit message must not contain NUL bytes.")
        message_bytes = raw_bytes
    elif ns.replace is not None:
        old_str, new_str = ns.replace
        if "\x00" in old_str or "\x00" in new_str:
            raise GitEditError("--replace arguments must not contain NUL bytes.")
        replace_old = old_str
        replace_new = new_str
    elif ns.regex is not None:
        pattern_str, repl_str = ns.regex
        if "\x00" in pattern_str or "\x00" in repl_str:
            raise GitEditError("--regex arguments must not contain NUL bytes.")
        try:
            compiled = re.compile(pattern_str)
        except re.error as exc:
            raise GitEditError(f"Invalid regular expression: {exc}") from exc
        regex_pattern = compiled
        regex_replacement = repl_str

    spec = replace(
        base_spec,
        message_bytes=message_bytes,
        message_text=message_text,
        replace_old=replace_old,
        replace_new=replace_new,
        regex_pattern=regex_pattern,
        regex_replacement=regex_replacement,
    )
    _validate_edit_spec_conflicts(spec)
    return spec


def _print_dry_run_plan(plan: RewritePlan) -> None:
    print("Dry-run plan (no objects written):")
    for old_oid, new_oid in plan.oid_map.items():
        print(f"  commit {old_oid} -> {new_oid}")
    for old_tag, new_tag in plan.tag_oid_map.items():
        print(f"  tag    {old_tag} -> {new_tag}")
    for old_nc, new_nc in plan.notes_commit_map.items():
        print(f"  notes  {old_nc} -> {new_nc}")
    for ref_up in plan.ref_updates:
        print(f"  ref    {ref_up.refname}: {ref_up.old_oid} -> {ref_up.new_oid}")


def main(argv: Sequence[str] | None = None) -> int:
    """CLI entry point for git-edit."""
    parser = _build_parser()
    ns = parser.parse_args(argv)
    try:
        repo_path, explicit_repo = _resolve_cli_repo_path(ns.repo_paths)
        spec = _build_edit_spec(ns)
        ctx = _discover_repo_context(repo_path, explicit_repo=explicit_repo)
        plan, has_changes = _plan_rewrites(
            ctx=ctx,
            spec=spec,
            commits=ns.commit,
            ranges=ns.range,
            roots=ns.root,
            use_all=ns.all,
            allow_dirty=ns.allow_dirty,
            rewrite_tags=ns.rewrite_tags,
            rewrite_notes=ns.rewrite_notes,
            strip_signatures=ns.strip_signatures,
        )
        if not has_changes:
            print("No commits changed (metadata already matches target value).")
            return 0
        if ns.dry_run:
            _print_dry_run_plan(plan)
            return 0
        _write_objects_and_commit_refs(ctx, plan, spec.reflog_summary())
        print(
            f"Rewrote {len(plan.oid_map)} commit(s) and updated "
            f"{len(plan.ref_updates)} ref(s)."
        )
        return 0
    except GitEditError as exc:
        sys.stderr.write(f"Error: {exc}\n")
        return 1


if __name__ == "__main__":
    sys.exit(main())
