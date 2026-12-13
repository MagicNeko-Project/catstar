# Backup Orchestrator

A strongly-typed Go backup orchestrator supporting Restic, BTRFS snapshot + Restic, and streaming Tar-over-SSH backup strategies with telemetry pings, failure notifications, and secret redaction.

## Architecture & Modules

* **`cmd/catstar-backup/`**: Entry point that loads YAML configuration, wires dependencies, handles signals, and exits with the aggregated status code.
* **`internal/clock/`**: Timezone-aware `Provider` abstraction (`RealClock`, `MockClock`) for deterministic timestamp and summary-hour testing.
* **`internal/config/`**: Parses and strictly validates YAML configuration (`KnownFields`, `${VAR}` braced environment expansion with fail-closed unset-variable checks, unique job names, and strategy invariants).
* **`internal/backup/`**:
  * **`orchestrator.go`**: Executes configured backup and maintenance jobs sequentially and aggregates outcomes.
  * **`strategies/`**: Implements backup and maintenance engines (`ResticEngine`, `BtrfsResticEngine`, `ResticForgetEngine`, `ResticPruneEngine`, `TarSSHEngine`, `TestEngine`) over an injectable `CommandFactory` / `Process` abstraction for safe unit testing.
* **`internal/notify/`**: Dispatches notifications concurrently via a composite notifier (Telegram, Discord, Debug).
* **`internal/observability/`**: Provides secret redaction (including URL-encoded repository passwords), memory-bounded log capture, hardened HTTP client construction, and telemetry start/end/upload calls.
* **`internal/runner/`**: Coordinates end-to-end execution lifecycle, telemetry reporting, log upload fallback, and failure/summary notifications.

## Operational Semantics

### Multi-Job Exit Codes
All configured jobs execute sequentially even when an earlier job fails, and errors are aggregated via `errors.Join`. The final process exit code follows **last-fatal-wins**:
* If one or more jobs fail fatally, the exit code is the last fatal job's positive exit code (or `1` if none reported a positive code).
* If no fatal failures occurred and one or more Restic backup jobs returned exit code `3` (unreadable files, snapshot still saved and valid), the run is treated as partial success with exit code `3`.
* Otherwise, the process exits `0`.

### Restic Retention & Pruning (`restic_forget`, `restic_prune`)
* **`restic_forget` jobs** run `restic forget` with typed retention flags (`keep_last`, `keep_hourly`, `keep_daily`, `keep_weekly`, `keep_monthly`, `keep_yearly`, `keep_within`; at least one required), optional snapshot filters (`hosts`, `tags`, `paths`), snapshot grouping (`group_by` — omitted uses Restic's default `host,paths`; `group_by: ""` disables grouping via `--group-by=`), `dry_run`, and opt-in `prune: true` (defaults to `false`, matching `restic forget`).
* **`restic_prune` jobs** run standalone `restic prune` (with optional `dry_run`), suited for running unconditional pruning on a separate cadence/timer or after one or more `restic_forget` jobs.
* Both strategies can be chained serially after backup jobs in the same YAML config or scheduled independently in a dedicated maintenance config, and both inherit systemd `CACHE_DIRECTORY` and secret redaction.

### Nested BTRFS Subvolumes
* **`restic` jobs** pass `--one-file-system` by default (`one_file_system: true`). Because Linux assigns nested BTRFS subvolumes a distinct `st_dev`, Restic skips their contents unless `one_file_system: false` is set or each nested subvolume is configured as its own job.
* **`btrfs_restic` jobs** rely on `btrfs subvolume snapshot -r`, which by kernel design does not snapshot nested subvolumes (nested mount points appear as empty directories inside the snapshot). Configure each subvolume explicitly under `btrfs_restic.subvolumes` to include its contents. Each run acquires a non-blocking exclusive `flock` on the `snapshots_root` directory descriptor (held through post-run cleanup) so overlapping runs fail fast rather than deleting active snapshots.
* **`tar_ssh` jobs** always pass `--one-file-system`, so nested BTRFS subvolumes are archived as empty directories with exit code `0`. Use `restic` or `btrfs_restic` when backing up multi-subvolume layouts.

### Restoring `tar_ssh` Archives
`tar_ssh` requires GNU `tar` (for `--xattrs`, `--acls`, `--numeric-owner`, `--one-file-system`, and exit code `1` handling) and supports three mutually exclusive encryption modes:
* **`age_recipients`** *(recommended)*: in-process streaming `age` X25519 public-key encryption (`tar | in-process zstd | in-process age | ssh`); the backup host only stores public `age1...` keys and cannot decrypt historical archives.
* **`age_passphrase`**: in-process streaming `age` scrypt passphrase encryption (`tar | in-process zstd | in-process age | ssh`).
* **`openssl_type` + `openssl_password`** *(legacy)*: `tar | in-process zstd | openssl enc -<cipher> -pbkdf2 -salt | ssh`.

All modes stream over OS pipes with no remote byte-count ACK: real downstream failures exit non-zero, while a misconfigured remote command that exits `0` early on an archive smaller than the OS pipe buffer (~64 KiB on Linux) cannot be detected locally (`age` AEAD still detects truncation on restore).

Restore `age` archives (`--xattrs-include='*'` is required on GNU `tar` extract to restore non-`user.*` namespaces such as `security.capability`; omit `-i key.txt` to prompt for a passphrase when encrypted with `age_passphrase`):
```bash
age -d -i key.txt backup.tar.zst.age \
  | zstd -d \
  | tar -xpf - --xattrs --xattrs-include='*' --acls --numeric-owner -C /restore/target
```

Restore OpenSSL archives (`-pbkdf2`):
```bash
openssl enc -d -aes-256-cbc -pbkdf2 -salt -in backup.tar.zst.enc \
  | zstd -d \
  | tar -xpf - --xattrs --xattrs-include='*' --acls --numeric-owner -C /restore/target
```

Restore legacy OpenSSL archives created without `-pbkdf2` (replace cipher to match; add `-md md5` if the archive was created with OpenSSL < 1.1.0 and decrypted on OpenSSL 1.1.1+/3.x):
```bash
openssl enc -d -aes-256-cbc -salt -in legacy-backup.tar.zst.enc \
  | zstd -d \
  | tar -xpf - --xattrs --xattrs-include='*' --acls --numeric-owner -C /restore/target
```

## Testing & Build

All destructive strategies use `MockCommandFactory` in unit tests so tests never touch host subvolumes or remote servers.

```bash
cd app/catstar-backup
go test -race ./...
go build -o bin/catstar-backup ./cmd/catstar-backup
```
