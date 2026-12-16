# segproxy

Single-writer, local-authoritative segment-coalescing HTTP proxy implementing the restic REST Backend API v1/v2 over WebDAV (`rclone serve webdav`).

## Architecture

`segproxy` lets low-resource restic clients write small packs (8–16 MiB) while storing large immutable `.seg` objects (256–512 MiB) on high-latency or small-file-hostile remote backends:

```text
restic clients (RESTIC_PACK_SIZE=8..16)
        │  HTTP / Basic Auth (restic REST API v1/v2)
        ▼
segproxy (SQLite WAL + local meta/ staging/ cache/ + local locks/)
        │  Sequential streaming PUT / byte-range GET over loopback
        ▼
rclone serve webdav --vfs-cache-mode off
        │
        ▼
Remote storage (/segments/<ulid>.seg + /meta/meta-<seq>.db.zst[.enc])
```

- **Local control plane:** `locks/`, `LIST`, `HEAD`, and metadata `GET` (`config`, `keys`, `snapshots`, `index`) are served locally without contacting the remote. Data packs up to `--cache-max-pack-size` (default `32MiB`; raise to `64MiB`–`128MiB` for migrated large-pack repositories) are coalesced into `cache/`.
- **Split metadata remote (`--meta-remote`):** Optionally sends `meta-{seq}` snapshots to a separate low-latency WebDAV endpoint so `--data-remote` handles only `.seg` files.
- **Durability & shutdown:** Unflushed uploads stay fsynced in `staging/` until a size-packed segment (or solo oversized object) reaches `--segment-size` (`256MiB`), or until `--flush-max-age` (`2h`) / `--staging-cap` pressure / `--flush-on-snapshot` force-flushes remaining objects (up to `--flush-concurrency` `2` parallel `.seg` uploads). `SIGTERM` drains active HTTP requests, cancels background workers/admin RPCs, closes SQLite, and exits without blocking on remote uploads; the next start resumes flushing `staging/`. Under systemd `Type=notify`, `segproxy serve` emits `READY=1` once startup recovery, fencing, and listeners are ready and `STOPPING=1` when the 90s shutdown drain begins (set `TimeoutStartSec >= 120s` and `TimeoutStopSec >= 105s`). Run `segproxy flush` before decommissioning or wiping `--data-dir`; `flush` exit `0` durability equals remote `PUT`-ack durability.
- **Multi-repo & `--private-repos`:** Supports both root (`/`) and 1–2 segment repo subpaths (`/<repo>/`, `/<user>/<repo>/`, created via `restic init`) sharing one `meta.db`, `staging/`, `cache/`, and remote `.seg` pool. With `--htpasswd` and `--private-repos`, each user is restricted to `/<user>` and `/<user>/*` (root `/` is forbidden). Use `--repo <name>` with `export`, `undelete`, or `delete-repo` to target a specific repository (or `--all-repos` with `export` to materialize every active repository under `--dest`).
- **Compaction & reclaim gates:** Repacking fetches retained objects via gap-coalesced byte-range reads by default (`--compact-read-mode range`, or `stream` to download full candidate segments) and stages a temporary `.seg` up to `--segment-max-size` (`512MiB`) in `tmp/`. Keep at least `--segment-max-size + 512MiB` free beyond `--disk-cap`, or compaction skips repacking with a warning rather than starving incoming writes. Reclamation is gated by `--tombstone-grace` (`336h`), `--compact-min-segment-age` (`24h`), `--compact-drain-delay` (`1h`), and a `24h` minimum age before sweeping unrecorded crash-orphan `.seg` files. `segproxy compact` prints a JSON report of repacked, deleted, and skipped counts.
- **Single-writer fencing:** Fencing requires strong list-after-write consistency on `--meta-remote` (or `--data-remote` when unsplit) and performs header read-back verification after each `meta-{seq}` publish. It is a safety net against accidental dual-writer deployment, not a distributed lock over eventually-consistent `LIST` remotes.

## Build

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/segproxy ./cmd/segproxy
```

## Subcommands

- `serve`: Run the restic REST proxy, background flusher, metadata publisher, and compactor.
- `bootstrap`: Rebuild `--data-dir` from the latest valid remote `meta-{seq}` and replay newer tail `.seg` files (`meta/` hydrates lazily on `serve` startup, in the background, and on read).
- `rebuild-from-segments`: Rebuild local state by scanning raw 48-byte `RSEG` headers across all remote `.seg` files.
- `export`: Extract one (`--repo`) or all (`--all-repos`) standard local restic repositories into `--dest <dir>` (from remote `meta-{seq}`, `--from-segments`, or local `--data-dir`).
- `undelete`: Revive tombstoned objects within `--tombstone-grace`.
- `delete-repo`: Tombstone a repository's active objects (reversible via `undelete` within `--tombstone-grace`), remove its local `locks/`, and publish `meta-{seq}`.
- `verify`: Verify remote segment inventory, latest metadata snapshot integrity, and optional SHA-256 range sampling.
- `flush`: Trigger immediate flush and `meta-{seq}` publish on a running daemon via `--admin-sock`.
- `compact`: Trigger immediate compaction, draining-segment cleanup, and orphan `.seg` sweep via `--admin-sock`.
- `version`: Print version and build metadata.

## Client Configuration

```bash
export RESTIC_REPOSITORY="rest:http://segproxy-host:8000/"
export RESTIC_PASSWORD_FILE="/etc/restic/password"
export RESTIC_PACK_SIZE=8          # 8 MiB for <=1 GiB RAM hosts; 16 MiB default

# Backup
restic backup /data

# Routine retention (daily/weekly): zero remote data downloads; deletes 100%-unused packs
restic forget --keep-daily 14 --keep-weekly 8 --keep-monthly 12 --prune --repack-cacheable-only

# Periodic defrag (monthly/quarterly, or when `restic prune --dry-run` shows high unused %):
# reclaims dead blobs inside partially-used data packs (encrypted packs are opaque to segproxy)
restic prune --max-unused 15% --max-repack-size 2G
```

## Outage Behavior

- **Runtime:** Uploads continue into `staging/` up to `--staging-cap` (`3.5GiB`), then return `503 Service Unavailable` with `Retry-After: 5`. Failed segment uploads revert `FLUSHING` to `STAGED`, and the flusher backs off exponentially (`15s`–`5m`) until connectivity returns or `segproxy flush` runs. Local reads remain available.
- **Startup:** `--meta-remote` (and `--data-remote` when unsplit) is always fail-closed for the single-writer fence check. When `--meta-remote` is separate, `--data-remote` fails fast on a fresh `--data-dir` and starts degraded on an initialized `--data-dir`, recovering automatically once reachable.

## Security, Recovery, and Export

- **Reversible deletes:** `DELETE` on flushed objects and pinned metadata marks rows `TOMBSTONED` until `--tombstone-grace` (`336h`) expires and compaction repacks the segment; unflushed `STAGED` `data/` packs are freed immediately on `DELETE`. To recover within the grace window:
  ```bash
  segproxy undelete --since 24h
  restic repair index   # reads pack headers in data/ (caches uncached packs <= --cache-max-pack-size)
  ```
- **Host hardening & transport:** `--listen` defaults to plain HTTP on `127.0.0.1:8000`; pass `--tls-cert` and `--tls-key` to serve HTTPS directly (TLS 1.2+, auto-reloads on file change without restart), or terminate TLS in a reverse proxy or encrypted tunnel (WireGuard/Tailscale) whenever exposing `segproxy` beyond loopback, especially with `--htpasswd`. `--data-remote` and `--meta-remote` accept `http://`, `https://` (honoring `SSL_CERT_FILE` and `SSL_CERT_DIR` for custom CAs), `unix:///path/to.sock` (pair with `rclone serve webdav --addr unix:///path/to.sock` to avoid opening a loopback TCP port), or a local/mounted directory (`file:///abs/path` or `/abs/path`). Clients hold only REST credentials, not backend storage credentials. Harden the proxy host with `--meta-key-file` (32-byte `XChaCha20-Poly1305` key for `meta-{seq}`), `GOMEMLIMIT=192MiB`, restricted SSH/admin access, and provider-side versioning or object lock (`>= --tombstone-grace`) where available.
- **Raw-segment recovery semantics:** `.seg` files are immutable and record object additions only; `DELETE` tombstones live in `meta-{seq}`. Consequently, `export --from-segments`, `rebuild-from-segments`, and `bootstrap` falling back past corrupt trailing `meta-{seq}` snapshots perform fail-safe superset recovery and may resurrect previously deleted snapshots or objects still present in uncompacted segments.
- **Exporting to a standard restic repository:**
  ```bash
  # Remote only (pass --resume to continue an interrupted export or skip SHA-256 verified files):
  segproxy export --dest /mnt/restic-repo --data-remote http://127.0.0.1:8081 --meta-key-file /etc/segproxy/meta.key

  # Accelerated with a stopped local --data-dir:
  segproxy export --dest /mnt/restic-repo --data-dir /var/lib/segproxy --data-remote http://127.0.0.1:8081

  # Export all repositories (root repo at --dest, named repos at --dest/<repo>):
  segproxy export --dest /mnt/restic-repos --all-repos --data-remote http://127.0.0.1:8081 --meta-key-file /etc/segproxy/meta.key

  # Without remote meta-{seq} snapshots:
  segproxy export --dest /mnt/restic-repo --data-remote http://127.0.0.1:8081 --from-segments

  restic -r /mnt/restic-repo check --read-data
  ```

## Future Extensions

- **Split-privilege remote GC:** Separate daily append-only proxy operation (`--no-delete`, `PUT`/`GET`/`LIST` credentials only) from a scheduled privileged GC job (`gc-remote`, `DELETE` credentials) for cryptographic defense against full proxy-host compromise without provider-side object locks.
