# syncd

Stateless declarative compiler and `execve` launcher for hardened, private Syncthing nodes and private `strelaysrv` relays, built as a static Go binary (`CGO_ENABLED=0`).

## Architecture

`syncd` treats Syncthing's `config.xml` strictly as an ephemeral build artifact. At service startup it validates the read-only YAML specification, derives the local Device ID from persistent `identity/cert.pem`, resolves secret files (`token_file`, `password_file`), compiles a locked-down `config.xml` into tmpfs (`runtime_dir`), reconciles managed `.stignore` files on mounted folders, and replaces itself with `syncthing serve` via `execve(2)`.

- **Traffic lockdown enforced on every render:**
  - Global discovery disabled (`globalAnnounceEnabled=false`, explicit empty `<globalAnnounceServer>`).
  - Local LAN discovery disabled by default (`localAnnounceEnabled=false`; opt-in via `transport.local_discovery: true`, which also includes `dynamic` on peer device addresses so Syncthing discovers and upgrades to direct LAN links alongside private relays while global discovery remains disabled; direct LAN connections require `transport.listen` on at least one peer).
  - UPnP/NAT-PMP disabled (`natEnabled=false`).
  - STUN disabled (`stunKeepaliveStartS=0`, `stunKeepaliveMinS=0`, explicit empty `<stunServer>`).
  - Public relay pool impossible: `<relaysEnabled>` is enabled only when explicit private `transport.relays` are configured, and `"default"`/`dynamic+...` addresses are rejected during YAML validation.
  - Outbound-only nodes (`listen: []`, `relays: []`) emit explicit empty `<listenAddress></listenAddress>` so Syncthing's default listeners are cleanly suppressed.
  - Usage reporting (`urAccepted=-1`), crash reporting (`crashReportingEnabled=false`), auto-upgrades (`autoUpgradeIntervalH=0` + `--no-upgrade` + `STNOUPGRADE=1`), browser auto-launch (`--no-browser`), port probing (`STNOPORTPROBING=1` and pre-compiled `config.xml`), remote device name overwrites, `introducer`, and `autoAcceptFolders` are all disabled.
  - Emits `<configuration version="37">` for compatibility with both Syncthing v1.23+ distro packages and Syncthing v2.x.
- **Mount safety and `.stignore`:**
  - `run` never creates missing folder paths or `.stfolder` markers; managed `.stignore` files (using Syncthing's `//` comment header) are reconciled only when both the folder directory and `.stfolder` already exist, and written only when bytes change. On a fresh database (`seq == 0`), Syncthing itself still creates missing folder roots on startup unless prevented by OS/systemd mount controls (e.g. `RequiresMountsFor=` or immutable mountpoints).
  - First-time folder creation is explicit via `syncd init-folders`.
  - Optional folder file versioning (`versioning.type`: `trashcan`, `simple`, or `staggered`) compiles directly to Syncthing's `<versioning>` XML on `sync` and `receive` folders (disallowed on `send` and `receive_encrypted`).
- **Optional local control socket:**
  - Omit `control` (or set `control: { enabled: false }`) to emit `<gui enabled="false">` and disable Syncthing's HTTP stack completely.
  - Enable `control` (`control: { enabled: true }` or `control: {}` to use the OS-native default socket—`/run/syncd/api.sock` on Linux root, `$XDG_RUNTIME_DIR/syncd/api.sock` on Linux user, `~/Library/Caches/syncd/api.sock` on macOS—or `control: { socket: /run/syncd/default/api.sock }` for multi-instance systemd templates) to bind a `0600` Unix socket with an ephemeral 32-byte random API key written next to the socket (`api.key`, `0600`) and injected via `STGUIAPIKEY` (never stored in `config.xml`).
- **Private relay launcher (`syncd relay`):**
  - Verifies relay keys, reads `token_file`, and replaces itself with `strelaysrv` enforcing `-pools=`, `-status-srv=`, and `-nat=false`.

## Build

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/syncd ./cmd/syncd
```

## Subcommands

All config-reading subcommands accept `-c` / `--config` and fall back to `$SYNCD_CONFIG` (or `$SYNCD_RELAY_CONFIG` for relay commands), then the user config directory (`~/.config/syncd/{config,relay}.yaml` on Linux, `~/Library/Application Support/syncd/{config,relay}.yaml` on macOS) and `/etc/syncd/{config,relay}.yaml` (non-root checks user config first; root checks `/etc/syncd` first). Path fields in YAML and CLI path flags/env vars support leading `~` and `~/`.

| Command | Purpose |
| --- | --- |
| `syncd init [-c <yaml>] [--dir <path>] [--relay]` | Generate persistent ECDSA P-384 `cert.pem`/`key.pem` if absent and print Device ID |
| `syncd id [-c <yaml>] [--dir <path>]` | Print local node Device ID from `cert.pem` |
| `syncd relay-id [-c <relay.yaml>] [--dir <path>]` | Print relay Device ID from relay `cert.pem` |
| `syncd validate [-c <yaml>] [--relay] [--skip-secrets]` | Strictly validate YAML schema, Device ID checksums, references, and secret files |
| `syncd render [-c <yaml>] [--show-secrets]` | Compile and print hardened `config.xml` (secrets redacted by default) |
| `syncd init-folders [-c <yaml>]` | Explicitly create missing folder directories and `.stfolder` markers |
| `syncd run [-c <yaml>] [--dry-run]` | Prepare ephemeral runtime dir, sync `.stignore`, and `execve` `syncthing serve` |
| `syncd relay [-c <relay.yaml>] [--dry-run]` | Verify relay keys and `execve` private `strelaysrv` |
| `syncd status [-c <yaml> \| --socket <path>] [--json]` | Inspect live node and folder sync status |
| `syncd peers [-c <yaml> \| --socket <path>] [--json]` | Inspect live peer connection status |
| `syncd conflicts [-c <yaml> \| --socket <path>] [--json]` | Scan mounted folders for `*.sync-conflict-*` files |
| `syncd rescan [-c <yaml> \| --socket <path>] [--folder <id>] [sub...]` | Trigger folder rescan via control socket |
| `syncd version` | Print version and build metadata |

Runtime directory precedence: `runtime_dir` in YAML > `$RUNTIME_DIRECTORY/runtime` > `/run/syncd/runtime` (Linux root) > `$XDG_RUNTIME_DIR/syncd/runtime` (Linux user) > `os.UserCacheDir()/syncd/runtime` (macOS and non-root fallback) > `/run/syncd/runtime`. When running `syncd run` directly outside systemd on macOS or without a tmpfs runtime directory, `0600` files in `runtime_dir` remain on disk after `syncthing` exits.

State directory defaults when `identity`, `data_dir`, or `keys_dir` are omitted (also used by zero-flag `syncd init`, `syncd id`, and `syncd relay-id` before a config file exists): `$STATE_DIRECTORY` > `/var/lib/syncd` (Linux root; `/var/lib/syncd-relay/keys` for relays) > `~/Library/Application Support/syncd` (macOS) > `$XDG_DATA_HOME/syncd` or `~/.local/share/syncd` (Linux user), storing node state in `identity/` and `data/` and non-root relay keys in `relay-keys/` (`keys/` under `$STATE_DIRECTORY`). Multi-instance systemd template configs (`syncd@<instance>.service`) should continue setting `identity`, `data_dir`, and `keys_dir` explicitly so administrative commands run outside systemd resolve the same directories.

## Deployment (systemd)

```bash
sudo install -d -m 0750 /etc/syncd
sudo cp syncd.example.yaml /etc/syncd/default.yaml
sudo syncd init -c /etc/syncd/default.yaml
sudo syncd validate -c /etc/syncd/default.yaml
sudo syncd init-folders -c /etc/syncd/default.yaml
sudo systemctl enable --now syncd@default.service
```

For a private relay host:

```bash
sudo install -d -m 0750 /etc/syncd
sudo cp relay.example.yaml /etc/syncd/relay-default.yaml
sudo syncd init --relay -c /etc/syncd/relay-default.yaml
sudo syncd validate --relay -c /etc/syncd/relay-default.yaml
sudo systemctl enable --now syncd-relay@default.service
```
