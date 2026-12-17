# segproxy

A restic REST server that packs many small restic objects into a few large files before they reach a slow or small-file-hostile remote. One daemon writes to the remote; restic clients talk only to the daemon.

```text
restic clients (RESTIC_PACK_SIZE=8..16)
        │  restic REST API v1/v2, optional Basic Auth and TLS
        ▼
segproxy serve   (data directory: catalog, staging, cache, restic locks)
        │  sequential PUT, byte-range GET
        ▼
rclone serve webdav --vfs-cache-mode off   (or a local directory)
        │
        ▼
remote   /segments/<id>.seg   /meta/meta-<sequence>.db.zst[.enc]
```

## Terms

Help text, errors, logs, JSON reports and this document use one word per concept.

| Term | Meaning | On disk |
| --- | --- | --- |
| repository | One restic repository, named by zero, one or two path components: `/`, `/laptop`, `/alice/laptop`. Flags and JSON keys shorten it to `repo`. | |
| object | One file a restic client uploads, of type `config`, `keys`, `snapshots`, `index` or `data`. A `data` object is a data pack. | |
| restic lock | A restic `locks` file. Unlike objects, it lives only on local disk, is not in the catalog, and is deleted at once. | `locks/` |
| staged object | An uploaded object held on local disk until it is flushed. | `staging/` |
| flush | Pack staged objects into a segment and upload it to the data remote. | |
| segment | A large immutable file of objects, written by a flush or by compaction. | `/segments/<id>.seg` on the data remote |
| catalog | The local database that records every object, segment and tombstone. It is the authority. | `meta.db` |
| catalog backup | A compressed, optionally encrypted copy of the catalog, published under an increasing sequence. Recovery starts from it. The five newest are kept. | `/meta/meta-<sequence>.db.zst[.enc]` on the catalog remote |
| data remote | Where segments are stored (`--data-remote`). | |
| catalog remote | Where catalog backups are stored: the data remote, unless `--catalog-remote` names another. | |
| pinned object | A `config`, `keys`, `snapshots` or `index` object. A copy stays on local disk so restic never waits on the data remote for it. | `meta/` |
| cache | Local copies of data packs that were read or recently flushed. | `cache/` |
| data directory | The daemon's local state (`--data-dir`). One process holds it at a time, and all of it must be on one filesystem. | also `tmp/`, `proxy.lock` |
| tombstoned | Deleted but recoverable. A tombstoned object can be undeleted until compaction purges it, which happens no sooner than the tombstone grace. | |
| compaction | The scheduled job that rewrites sparse segments without their purged objects. A replaced segment is draining until the drain delay passes and is then removed. An orphan segment is a segment file the catalog does not know. | |
| writer | Whatever publishes catalog backups from one data directory: the daemon, `bootstrap`, or a command in direct mode. Each data directory has its own writer ID. | |
| degraded | The daemon is serving, but a remote is failing or pinned objects are missing locally. | |
| failing | The daemon's last attempt to work with a remote failed and is being retried. The cause is usually the remote, but `last_error` can also name a local problem such as a full disk. | |

On disk, "meta" names three different things: `meta.db` is the catalog, `/meta/` on the catalog remote holds catalog backups, and `meta/` in the data directory holds pinned objects.

## Commands

| Command | Purpose | Needs |
| --- | --- | --- |
| `serve` | Run the daemon. | |
| `status` | Show whether the daemon is degraded, the health of each remote, the latest catalog backup sequence, and staging and cache sizes. | running daemon |
| `flush` | Flush every staged object and publish a catalog backup now. | running daemon |
| `compact` | Run compaction now. | running daemon |
| `verify` | Check the remotes against the catalog; `--sample` also reads objects back and compares their SHA-256. | running daemon, or `--data-dir` with `--data-remote` |
| `delete-repo` | Tombstone every object of the repository named by `--repo` and remove its restic locks. | running daemon, or `--data-dir` |
| `undelete` | Undelete tombstoned objects. | running daemon, or `--data-dir` |
| `bootstrap` | Rebuild a data directory from the remotes. | stopped daemon, both remotes |
| `export` | Write repositories out as plain restic repositories. | the remotes, optionally a stopped daemon's data directory |

`segproxy <command> --help` lists every flag with its default; that output is the flag reference.

**Daemon or direct.** `verify`, `delete-repo` and `undelete` talk to the running daemon through `--admin-sock`. With `--data-dir` they work directly on the data directory of a stopped daemon instead. Daemon mode and direct mode are selected explicitly, with no automatic fallback. In direct mode `delete-repo` and `undelete` publish a catalog backup of their change only if `--data-remote` is given; otherwise the daemon publishes it some minutes after its next start. Give `--catalog-remote` and `--catalog-backup-key-file` exactly as the daemon runs with them: a missing key publishes an unencrypted catalog backup, and a missing catalog remote publishes to the data remote.

**Output.** A command prints one JSON report on stdout. Errors print on stderr as `error: <what failed>`, often followed by `hint: <what to do>`. Hints after a success also go to stderr, so stdout is always safe to pipe into `jq`.

| Exit code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | The command failed. |
| 2 | The command line is wrong. |
| 3 | `verify` ran and its report lists a problem. |

Three results need a second look:

- `status` exits 0 whenever the daemon answers. Monitoring must read `degraded`. `pinned_objects_missing` counts pinned objects still to be fetched from the data remote, `segments` counts segments in use (not draining ones), and `staged_bytes` counts staged data packs.
- `delete-repo` and `undelete` report `"catalog_backup_sequence": null` when no catalog backup of the change was published. If publishing fails after the change was made, they exit 1 with `the change is recorded in the catalog but no catalog backup was published`. The daemon publishes once it can, so repeating the command is unnecessary, unless you then recover with `bootstrap`, which discards the change: run the command again afterwards.
- `verify` exits 3 for a missing segment, a size mismatch, a failed sample, and a catalog backup that is unreadable, missing after one was published, or cannot be listed. It exits 1 if it could not run, for example when the data remote cannot be listed.

## Running the daemon

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/segproxy ./cmd/segproxy

segproxy serve --data-remote http://127.0.0.1:8081 --catalog-backup-key-file /etc/segproxy/catalog-backup.key
```

- **Remotes.** `--data-remote` and `--catalog-remote` accept `http://`, `https://` (honoring `SSL_CERT_FILE` and `SSL_CERT_DIR`), `unix:///path/to.sock` (pair with `rclone serve webdav --addr unix:///path/to.sock`), or a local directory (`file:///abs/path` or `/abs/path`). A separate, low-latency catalog remote keeps catalog backups off a slow data remote.
- **Clients.** `--listen` serves plain HTTP on `127.0.0.1:8000` by default. Pass `--tls-cert` and `--tls-key` to serve HTTPS (TLS 1.2 or newer; the files are reloaded when they change), or put the daemon behind a reverse proxy or tunnel before exposing it beyond loopback. `--htpasswd` enables Basic Auth with bcrypt or `{SHA}` entries and is read once at startup. With `--private-repos` each user reaches only `/<user>` and `/<user>/*`, not the root repository. Clients hold REST credentials only, never the remote's. Repositories are created by `restic init` and share one catalog, staging, cache and pool of segments.
- **Encryption.** `--catalog-backup-key-file` names a 32-byte key; catalog backups are then encrypted with XChaCha20-Poly1305. Segments hold restic's own ciphertext either way.
- **Disk.** `--disk-cap` is a budget for the data directory that the daemon keeps by evicting cached data packs; staging, pinned objects and the catalog count toward it but are never evicted. Independently of the budget, the filesystem needs free space: below 512 MiB free, uploads are refused with status 507, and compaction is skipped unless `--segment-max-size` plus 512 MiB is free, because it builds its segment in `tmp/`.
- **systemd.** Under `Type=notify` the daemon sends `READY=1` once startup recovery has finished and both listeners accept connections, and `STOPPING=1` when shutdown begins. Shutdown waits up to 90 seconds for client requests and does not wait for segments to finish uploading; the next start resumes from staging. Set `TimeoutStartSec` to at least 120 s and `TimeoutStopSec` to at least 105 s. Use `Restart=on-failure`: a start fails when the catalog remote does not answer. `GOMEMLIMIT=192MiB` suits small hosts.
- **Admin socket.** `--admin-sock` (default `/run/segproxy/admin.sock`, so the unit needs `RuntimeDirectory=segproxy`) is open only to the user the daemon runs as. An empty value disables it, and with it every command that needs the running daemon.

Restic clients:

```bash
export RESTIC_REPOSITORY="rest:http://segproxy-host:8000/"
export RESTIC_PASSWORD_FILE="/etc/restic/password"
export RESTIC_PACK_SIZE=8          # 8 MiB for hosts with 1 GiB of RAM or less; 16 MiB is restic's default

restic backup /data

# Routine retention: no data is downloaded; only wholly unused packs are deleted
restic forget --keep-daily 14 --keep-weekly 8 --keep-monthly 12 --prune --repack-cacheable-only

# Occasional defragmentation of partly used packs, which the daemon cannot see into
restic prune --max-unused 15% --max-repack-size 2G
```

## How data moves

- **Client uploads** are written and fsynced to staging, then acknowledged. Listings, existence checks, restic locks and pinned objects are answered from local disk without contacting a remote.
- **Flush** happens when staged data reaches `--segment-size`, when a staged object is older than `--flush-max-age`, when a data pack no longer fits under `--staging-cap`, and on `segproxy flush`. With `--flush-on-snapshot` the daemon also tries to flush before acknowledging each restic snapshot. Up to `--flush-concurrency` segments upload in parallel.
- **Catalog backups** are published after a flush that carried a restic snapshot, config or key object, after every 16 segments, and after five idle minutes with unpublished changes. Compaction, `flush`, `bootstrap`, and `delete-repo` and `undelete` through the daemon publish one as well.
- **Reads** of data packs up to `--cache-max-pack-size` fetch the whole pack into the cache once; larger packs are streamed from the data remote by byte range. Raise the limit to 64–128 MiB for repositories migrated with large packs.
- **Before decommissioning** a host or wiping its data directory, stop the restic clients and run `segproxy flush`. When it exits 0, everything acknowledged before it ran is on the remotes.

## When a remote fails

- The daemon keeps accepting uploads into staging. Once a data pack no longer fits under `--staging-cap`, its upload waits up to 30 seconds for a flush to free space and is then answered 503 with `Retry-After: 5`. Other object types are always accepted. Reads that local disk can answer keep working. Failed flushes retry with a backoff from 15 seconds to 5 minutes.
- `segproxy status` reports `degraded` and, per remote, `failing`, `last_error` and, while a retry is pending, `retry_at`.
- At startup the catalog remote must answer, because the single-writer check depends on it; otherwise the start fails. With a separate catalog remote, a failing data remote still stops the first start on a fresh data directory, but lets a later start proceed degraded.

Log records worth alerting on:

| Level | Message | Meaning |
| --- | --- | --- |
| ERROR | `daemon stopped` | The daemon exited on a fatal error; `error` and `hint` say why. The exit code is 1 for every cause. |
| ERROR | `single-writer check failed` | See below. The daemon stops. |
| WARN | `data remote failing`, `catalog remote failing` | Logged once when a remote starts failing; `data remote recovered` or `catalog remote recovered` follows when it works again. |
| ERROR | `flush failed` | One pass of the flusher failed; `error` says why. It retries with backoff, so during a remote outage this repeats until the remote works again. |
| ERROR, WARN | `request failed` | A restic request was answered with status 500, or with 503 because the data remote could not be read; `operation`, `method`, `request_path` and `error` say why. |
| WARN | `upload refused` | An upload was answered 507 because the filesystem is nearly full. |
| ERROR, WARN | `compaction failed`, `compaction skipped` | A scheduled compaction did not run to the end, or was skipped for lack of disk space. |
| ERROR | `flush rollback failed` | Objects of a failed flush could not be returned to staging. |
| WARN | `TLS certificate reload failed` | The previous certificate stays in use. |

## Single writer

Two writers on the same remotes would overwrite each other's catalog backups. At startup, before every publish and before every compaction, the daemon compares its own sequence and writer ID with the newest catalog backup on the catalog remote, and after every publish it reads the file's header back. If the check fails, the daemon logs `single-writer check failed` and stops, and a restart fails the same way until an operator intervenes.

The check fails when the catalog remote holds a newer catalog backup than this data directory published, when the newest one at the same sequence carries another writer ID, or when its header is truncated, corrupt or of an unsupported format.

To recover, make sure only one daemon uses the remotes, then choose:

- `segproxy bootstrap` on the data directory that should continue restores the newest readable catalog backup on the catalog remote, whichever writer published it, and adds only the segments newer than that backup knows. The record of older segments this daemon flushed that the restored catalog backup does not know is lost; compaction later removes those segments as orphans.
- `segproxy bootstrap --from-segments` keeps every flushed object of both writers, but loses all tombstones.
- If the error names a catalog backup with a corrupt or truncated header and no second writer exists, the local catalog is still intact. Removing that one file from the catalog remote lets the daemon start again and loses nothing. Then run `segproxy flush`, so that the catalog remote holds a current catalog backup again.

Both forms of `bootstrap` replace the data directory's catalog, staging, cache and pinned objects, so staged objects that were never flushed are lost, and so is a change that `undelete` or `delete-repo` made but could not publish.

This is a guard against an accidental second daemon, not a distributed lock: it relies on the catalog remote listing a file immediately after it is written.

## Deleting and undeleting

A restic `DELETE` of an object and `segproxy delete-repo` only tombstone. Tombstoned objects stay recoverable for at least `--tombstone-grace` (336 hours by default):

```bash
segproxy undelete --since 24h
restic repair index   # only needed if restic prune had removed the objects
```

Compaction runs every `--compact-interval`. It rewrites a segment once less than `--compact-threshold` of its bytes is still needed and the segment is older than `--compact-min-segment-age`, and that rewrite purges the segment's objects whose tombstone grace has expired. A tombstoned object in a segment that is not yet sparse enough is kept, and can still be undeleted with an older `--since`. Compaction reads the objects it keeps by byte range (`--compact-read-mode stream` downloads whole segments instead), keeps the replaced segment as draining for `--compact-drain-delay`, and removes orphan segments older than 24 hours. `segproxy compact` reports what it did and what each of these waits held back.

Where the provider offers versioning or object lock, set it to at least the tombstone grace; it protects against a compromised or misbehaving daemon host. Under object lock, the daemon's own removals fail with a warning and are retried until the lock expires.

## Recovery

`bootstrap` rebuilds the data directory named by `--data-dir`, which has no default, and replaces its catalog, staging, cache and pinned objects. It needs both remotes and the same `--catalog-remote` and `--catalog-backup-key-file` the daemon runs with; with `--from-segments`, a missing key publishes an unencrypted catalog backup. It publishes a new catalog backup under a new writer ID, which stops any other daemon still using those remotes, so do not point it at the remotes of a running daemon to rehearse a restore; `export` reads the remotes without changing them. When it has to fall back past unreadable newer catalog backups, it removes those from the catalog remote; a wrong key makes every catalog backup unreadable.

- **Lost data directory.** `segproxy bootstrap --data-dir ... --data-remote ...` restores the catalog from the newest readable catalog backup and adds the segments flushed after it. Uploads that were acknowledged but not yet flushed are gone, and deletions made after that catalog backup reappear. Pinned objects are fetched again when the daemon starts, in the background, or when restic first reads them.
- **Lost catalog backups.** `segproxy bootstrap --from-segments --data-dir ... --data-remote ...` rebuilds the catalog by scanning every segment. Segments record uploads only, so tombstones are lost and deleted objects still present in a segment reappear. The same holds for `export --from-segments`, and for a bootstrap that has to fall back past unreadable newer catalog backups.
- **Damaged segments.** A segment that is corrupt or truncated partway is used up to the damage and logged as WARN `segment partly read`; `bootstrap` and `export` still exit 0. `segments_with_warnings` in the report counts them. Segments the command did not need to read are not checked; `verify --sample` is the check for those.
- **Leaving.** `export` writes plain restic repositories that restic reads directly. Name the repository with `--repo` (`--repo ""` is the root repository) or pass `--all-repos`; without either, it exports the root repository only if no other exists.

  ```bash
  # From the remotes alone; add --resume to continue an interrupted export
  segproxy export --dest /mnt/restic-repo --repo alice/laptop --data-remote http://127.0.0.1:8081 --catalog-backup-key-file /etc/segproxy/catalog-backup.key

  # Faster, with the data directory of a stopped daemon; the data remote supplies what it no longer holds
  segproxy export --dest /mnt/restic-repo --repo alice/laptop --data-dir /var/lib/segproxy --data-remote http://127.0.0.1:8081

  # Every repository: the root repository at --dest, the others at --dest/<repo>
  segproxy export --dest /mnt/restic-repos --all-repos --data-remote http://127.0.0.1:8081 --catalog-backup-key-file /etc/segproxy/catalog-backup.key

  restic -r /mnt/restic-repo check --read-data
  ```

- **Routine check.** Run `segproxy verify --sample 5%` from a timer and alert on any non-zero exit: 3 means the report lists a problem, 1 means the check could not run.

## Future extensions

- **Split-privilege remote cleanup:** separate the daemon's daily append-only operation (`--no-delete`, with `PUT`/`GET`/`LIST` credentials only) from a scheduled privileged job (`gc-remote`, with `DELETE` credentials) that removes draining and orphan segments, as a defense against a fully compromised daemon host where the provider has no object lock.
