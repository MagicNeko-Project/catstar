# netheal

Autonomous Linux network connectivity watchdog and self-healing daemon built as a static Go binary (`CGO_ENABLED=0`).

## Architecture

`netheal` runs concurrent connectivity probes, drives a deterministic healing state machine across reboots, enforces clock-jump-safe reboot budgets, integrates natively with systemd (`sd_notify` + watchdog), and persists post-mortem notifications until connectivity returns.

- **Concurrent probes (`tcp`, `dns`, `http`):**
  - Native Go TCP, DNS, and HTTP probes using the standard library networking stack.
  - Supports `family` (`any`, `ipv4`, `ipv6`), Linux `interface` binding via `SO_BINDTODEVICE`, fresh non-keepalive HTTP transports, and no-redirect captive-portal detection (`expected_status: 204` or `0` for any `2xx`).
  - Quorum policies: `any`, `all`, or integer `N`.
- **Healing state machine (`healthy` -> `degraded` -> `escalating` -> `circuit_open`):**
  - Adaptive probe cadence: `interval` (healthy), `retry_interval` (degraded), `cooldown_interval` (circuit open or `min_gap` deferral).
  - Boot grace via `/proc/uptime`: suppresses failure counting while interfaces initialize after boot, while still closing cross-reboot incidents immediately once probes succeed.
  - Ordered escalation ladder (`restart_unit`, argv-only `exec`, `reboot`) with per-step `soak` windows and bounded command output capture.
  - Atomic `state.json` persistence (`fsync` temp file + rename + parent directory `fsync`) keyed by `/proc/sys/kernel/random/boot_id`, with advisory `flock` single-instance protection and zero steady-state flash writes while healthy.
  - Clock-jump-safe reboot budget (`max_reboots`, `window`, `min_gap`): falls back to kernel uptime on backward wall-clock jumps and on implausible forward jumps (`wallElapsed > uptime + window`, such as an RTC-less host stepping via NTP) so reboot history is never prematurely erased and `min_gap` never stalls across epoch resets. Trade-off: after a genuine power-off longer than `window`, prior reboot entries remain counted until kernel uptime exceeds `window` (fail-safe).
- **Deferred post-mortem notifications (`ntfy`, `webhook`):**
  - Queued in `state.json` (bounded FIFO, per-target delivery deduplication) and delivered once connectivity returns.
  - Supports Bearer tokens via inline `token` or `token_file` with URL/credential redaction in error logs.
- **Systemd integration:**
  - Native Unix datagram `sd_notify` (`READY=1`, `STATUS=...`, `WATCHDOG=1`, `STOPPING=1`) with main-loop-liveness watchdog tracking.
  - Template unit `netheal@.service` supports multi-link hosts (`netheal@wan0.service`, `netheal@wg0.service`).

## Build

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/netheal ./cmd/netheal
```

## Subcommands

| Command | Purpose |
| --- | --- |
| `netheal run --config <path> [--state <path>] [--dry-run]` | Run the daemon loop |
| `netheal check --config <path> [--json]` | Run one probe cycle (`0` online, `1` offline, `2` config/usage error) |
| `netheal status [--config <path>] [--state <path>] [--json]` | Inspect persisted state, active incident, and reboot budget |
| `netheal validate --config <path>` | Strictly parse and validate YAML configuration |
| `netheal version` | Print version and build metadata |

## Deployment (systemd)

```bash
sudo install -d -m 0750 /etc/netheal
sudo cp netheal.example.yaml /etc/netheal/default.yaml
sudo netheal validate --config /etc/netheal/default.yaml
sudo netheal check --config /etc/netheal/default.yaml
sudo systemctl enable --now netheal@default.service
```

State file precedence: `--state` > `state_file` in YAML > `$STATE_DIRECTORY/state.json` > `/var/lib/netheal/state.json`.
