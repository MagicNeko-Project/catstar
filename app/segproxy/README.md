# segproxy

Single-writer, local-authoritative segment-coalescing HTTP proxy implementing the restic REST Backend API v1/v2 over a WebDAV backend (`rclone serve webdav`).

## Build

```bash
CGO_ENABLED=0 go build -o bin/segproxy ./cmd/segproxy
```

## Subcommands

- `serve`: Run the restic REST HTTP proxy, background segment flusher, metadata snapshot publisher, and compactor.
- `bootstrap`: Rebuild local state from the newest valid remote `meta-{seq}` snapshot and replay newer tail `.seg` files.
- `rebuild-from-segments`: Catastrophic recovery by scanning raw 48-byte `RSEG` records across remote `.seg` files.
- `undelete`: Revive tombstoned objects within `tombstone_grace`.
- `verify`: Read-only verification of remote segment inventory, latest metadata snapshot, and optional SHA-256 byte-range sampling.
- `flush`: Trigger an immediate segment flush and metadata snapshot publish on a running daemon via `--admin-sock`.
- `compact`: Trigger an immediate compaction, draining-segment cleanup, and crash-orphan `.seg` sweep via `--admin-sock`.
