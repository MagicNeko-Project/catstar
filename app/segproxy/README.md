# segproxy

Single-writer, local-authoritative segment-coalescing HTTP proxy implementing the restic REST Backend API v1/v2 over a WebDAV backend (`rclone serve webdav`).

## Architecture & Target Topology

`segproxy` decouples small client pack sizes (8–16 MiB) on resource-constrained hosts from large immutable remote objects (256–512 MiB `.seg` files) on high-latency or small-file-hostile storage backends:

```text
Low-end restic clients (RESTIC_PACK_SIZE=8..16)
        │  HTTP / Basic Auth (restic REST API v1/v2)
        ▼
Central segproxy daemon (SQLite WAL + local meta/ staging/ cache/ + local locks/)
        │  Sequential streaming PUT / byte-range GET over loopback
        ▼
rclone serve webdav --vfs-cache-mode off
        │
        ▼
Remote storage (/segments/<ulid>.seg + /meta/meta-<seq>.db.zst[.enc])
```

- **Local-authoritative control plane:** `locks/`, `LIST`, `HEAD`, and metadata `GET` (`config`, `keys`, `snapshots`, `index`) are served directly from local disk and SQLite without touching the remote. Data packs up to `--cache-max-pack-size` (default `32MiB`; raise to `64MiB`–`128MiB` for migrated large-pack repos) are coalesced into local `cache/`.
- **Optional split metadata remote (`--meta-remote`):** Routes `meta-{seq}` snapshots to a separate low-latency WebDAV endpoint so the primary `--data-remote` receives only immutable `.seg` files.
- **RPO & shutdown trade-off:** Unflushed backups live durably in local `staging/` until `--segment-size` (default `256MiB`) or `--flush-max-age` (default `2h`) is reached. On `SIGTERM`, `segproxy` drains active HTTP requests, stops workers cleanly, closes SQLite, and exits without blocking on remote uploads—the next start automatically resumes flushing `staging/`. Run `segproxy flush` explicitly before decommissioning or wiping `--data-dir`, or set `--flush-on-snapshot` for synchronous flush-and-publish on every snapshot upload.
- **Compaction headroom:** Repacking writes a temporary `.seg` in `tmp/` up to `--segment-max-size` (default `512MiB`) before uploading; ensure at least `--segment-max-size + 512MiB` of free disk headroom beyond `--disk-cap`, or compaction skips repacking with a warning rather than starving incoming uploads.

## Build

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/segproxy ./cmd/segproxy
```

## Subcommands

- `serve`: Run the restic REST HTTP proxy, background segment flusher, metadata snapshot publisher, and compactor.
- `bootstrap`: Rebuild local `--data-dir` from the newest valid remote `meta-{seq}` snapshot, replay any newer tail `.seg` files, and hydrate local `meta/`.
- `rebuild-from-segments`: Catastrophic recovery by scanning raw 48-byte `RSEG` headers across all remote `.seg` files when both local disk and remote `/meta/` are lost.
- `export`: Extract a complete, standard local restic repository into `--dest <dir>` (from remote `meta-{seq}`, raw `--from-segments`, or local-accelerated `--data-dir`) so `restic -r <dir>` works directly without `segproxy`.
- `undelete`: Revive tombstoned objects within `--tombstone-grace`.
- `verify`: Read-only verification of remote segment inventory, latest metadata snapshot integrity, and optional SHA-256 byte-range sampling.
- `flush`: Trigger an immediate segment flush and `meta-{seq}` publish on a running daemon via `--admin-sock`.
- `compact`: Trigger an immediate compaction, draining-segment cleanup, and crash-orphan `.seg` sweep via `--admin-sock`.
- `version`: Print binary version and build metadata.

## Recommended Client Configuration

Configure low-end clients with small packs and low-churn prune flags so routine retention sweeps are absorbed locally as tombstones without triggering remote pack downloads:

```bash
export RESTIC_REPOSITORY="rest:http://segproxy-host:8000/"
export RESTIC_PASSWORD_FILE="/etc/restic/password"
export RESTIC_PACK_SIZE=8          # 8 MiB for <=1 GiB RAM hosts; 16 MiB default otherwise

# Routine backup
restic backup /data

# Retention and prune (proxy absorbs deletes as tombstones for --tombstone-grace)
restic forget --keep-daily 14 --keep-weekly 8 --keep-monthly 12 --prune \
    --max-unused unlimited --repack-cacheable-only
```

## Backend Outage Behavior

- **Runtime outage:** Incoming uploads continue into local `staging/` up to `--staging-cap` (default `3.5GiB`). Once full, data pack `POST` requests return `503 Service Unavailable` with `Retry-After: 5` (retried automatically by `restic`). Failed segment uploads roll `FLUSHING` rows back to `STAGED` cleanly, and the background flusher backs off exponentially from `15s` to `5m` until remote connectivity recovers (or an explicit `segproxy flush` runs). Local reads of `meta/`, `staging/`, and `cache/` remain available throughout.
- **Startup outage:** `segproxy serve` fails closed at startup if the remote cannot be reached for `/segments` & `/meta` directory checks and the single-writer split-brain fence check.

## Security, Reversible Deletes, and Escape Hatch

- **Reversible `forget` and `forget --prune`:** Client `DELETE` requests on flushed objects (and pinned metadata) mark rows `TOMBSTONED` in SQLite without reclaiming remote bytes until `--tombstone-grace` (default `336h` / 14 days) expires and compaction repacks the segment. Unflushed `STAGED` `data/` packs deleted before reaching a segment are freed immediately rather than tombstoned. To undo a `forget --prune` within the grace window:
  ```bash
  segproxy undelete --since 24h
  restic repair index   # scans pack headers in data/ (fetches uncached packs <= --cache-max-pack-size into cache/)
  ```
- **Proxy host hardening:** Client machines hold only the restic REST endpoint and htpasswd credentials, never backend storage credentials. Because the proxy host holds delete authority for compaction, harden it like a backup server: enable `--meta-key-file` (32-byte key for `XChaCha20-Poly1305` on `meta-{seq}`), restrict SSH/admin access, set `GOMEMLIMIT=192MiB` in the service unit, and enable provider-side bucket versioning or object lock (WORM retention >= `--tombstone-grace`) where the backend supports it.
- **Migrating away (`segproxy export`):**
  ```bash
  # From remote storage alone (works on any machine):
  segproxy export --dest /mnt/restic-repo --data-remote http://127.0.0.1:8081 --meta-key-file /etc/segproxy/meta.key

  # Accelerated with a stopped local --data-dir (copies local meta/staging/cache first):
  segproxy export --dest /mnt/restic-repo --data-dir /var/lib/segproxy --data-remote http://127.0.0.1:8081

  # Catastrophic export with zero meta-{seq} snapshots:
  segproxy export --dest /mnt/restic-repo --data-remote http://127.0.0.1:8081 --from-segments

  restic -r /mnt/restic-repo check --read-data
  ```

## Deferred Roadmap: Split-Privilege Remote GC

For deployments requiring hard cryptographic defense against full proxy-host compromise without relying on provider-side object locks, a future extension can split remote credentials into two roles:

1. **Daily proxy role (`--no-delete`):** Runs `segproxy serve` with append-only remote credentials (`PUT`/`GET`/`LIST` only). Normal ingestion, flushing, and local `tombstone_grace` tracking operate normally, while remote `.seg` deletion is disabled.
2. **Scheduled privileged GC role (`segproxy gc-remote`):** Runs on a separate credential set (or isolated job) with `DELETE` permissions to repack segments past `tombstone_grace` and delete drained or orphaned `.seg` files.
