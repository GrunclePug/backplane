# backplane

A self-hosted server rack designer, live UniFi/homelab visualizer, and control plane.

![Backplane Rack Studio](docs/rack-studio.png)

## Overview

`backplane` combines an interactive 19-inch rack elevation and patch-cable designer with live hardware telemetry, IPAM, health probes, alerting, and public LAN kiosk displays. Bind mounted rack units to UniFi Network, Proxmox VE, and TrueNAS to see real-time switch port LEDs, PoE status, connected clients, VMs, and ZFS pool health, and execute audited actions such as PoE port power-cycles, VM power controls, and Wake-on-LAN. Live telemetry is kept in memory so background polling never churns SQLite, and Rack Studio morphs LEDs and meters in place without interrupting zoom, drag-and-drop, or patch mode. It ships as a single static pure-Go binary with embedded assets and SQLite persistence.

## Features

* **Interactive rack studio**: three-pane front, rear, and split front/rear U-elevation bench with multi-U drag-and-drop smart swap/reflow (including 1U nudging and full-depth rail preservation), top-anchored smart height resizing, resizable **rack monitors** and **rack shelves** that host attached/mounted child devices (e.g., Raspberry Pi behind a monitor or ISP modem on a shelf with clickable patchable ports and live telemetry), click-to-mount empty slots, searchable hardware palette with a custom template builder, zoom, keyboard shortcuts (`F`/`R`/`S`, `C`, `P`, `/`, `Esc`), and power/weight/space rollups.
* **In-place live updates**: SSE signals re-render rack elevations, Fleet tables, and inspectors with htmx morph swaps, so port LEDs, PoE badges, LCM screens, CPU/RAM bars, and probe status dots update in place without resetting zoom, selection, drag state, or patch mode.
* **Live patch cabling**: interactive rubber-band Bezier cable patching between physical ports with one-cable-per-port validation, one-click LLDP-discovered cable suggestions, hover cable tracing, and instant port hover telemetry cards (including SFP optical DOM RX/TX dBm and LLDP neighbors).
* **Deep UniFi Network integration (vendor-neutral core)**: paginated official UniFi Network Integration API v1 (`X-API-Key`, auto-detecting both UniFi OS `/proxy/network/integration/v1` and self-hosted `/integration/v1` controllers) with networks/VLANs→IPAM sync, WAN uplinks, Wi-Fi broadcasts, client reconnect/block, device Locate LED, and PoE port power-cycling. Adding optional local controller credentials unlocks per-port PoE watts, SFP optical DOM metrics, LLDP neighbor cable suggestions, AP radio utilization, `USP-Plug`/`USP-PDU-Pro` live metered power outlets (cycle & on/off), PoE/port admin toggles, and real-time WebSocket event push (`/wss/s/{site}/events`). Every feature uses vendor-neutral core capabilities so non-UniFi hardware stays first-class.
* **Unified Clients explorer (`/clients`)**: searchable wired and wireless client inventory across all network integrations with SSID, signal dBm, throughput, audited Reconnect/Block controls, and one-click jump links directly to the rack switch port.
* **Proxmox VE & TrueNAS (25.10+)**: cluster-aware Proxmox VE `/cluster/resources` discovery, guest IP lookup, verified UPID task polling for VM/LXC start, graceful shutdown, force stop, and reboot; pure-Go stdlib WebSocket JSON-RPC 2.0 (`wss:///api/current`) for TrueNAS 25.04+/25.10+ ZFS pools and alerts; plus subnet-aware Wake-on-LAN.
* **Prometheus `/metrics` (`node_exporter` / Telegraf) & SNMP (`v2c` / `v3`)**: zero-dependency pure-Go OpenMetrics `/metrics` scraper (CPU, RAM, hwmon temperatures, physical NIC speeds/bps/MACs, mounted disks) and pure-Go SNMPv2c & SNMPv3 USM (`MD5`/`SHA1`/`SHA224`/`SHA256`/`SHA384`/`SHA512` + `AES128`/`AES192`/`AES256`/`DES`) poller for non-UniFi switches, routers/firewalls, UPSes, PDUs, and `snmpd` hosts (`IF-MIB`/`ifXTable`, `POWER-ETHERNET-MIB`, `LLDP-MIB`, `HOST-RESOURCES-MIB`, `UCD-SNMP-MIB`, `LM-SENSORS-MIB`, `UPS-MIB`).
* **Opt-in live simulator**: pass `-demo` (or set `BACKPLANE_DEMO_SEED=true`) on an empty database to seed a sample 24U rack and simulated live telemetry using RFC 5737 documentation addresses.
* **Site-scoped IPAM & VLANs**: numeric IPv4/IPv6 sorting, one-click Next Free IP allocation, in-place editing, live conflict detection without overwriting static/reserved allocations, and site-scoped reconciliation from live inventory.
* **Health probes & incident alerting**: hybrid ICMP, TCP, and HTTP monitors with optional self-signed TLS skip, consecutive-failure flap damping, device-linked health badges in the rack elevation, and incidents for failed probes, unreachable integrations, offline devices, unhealthy storage pools, and TrueNAS's own warnings. The navigation shows how many are open. Discord or generic JSON webhooks are queued on disk and retried for up to a day, so an outage or restart doesn't lose them.
* **Custom & public LAN kiosk dashboards**: compose live rack elevations, switch port strips, metric tiles with editable warning/danger thresholds, probe groups, IPAM summaries, and editable quick-link cards. Dashboards start private by default and can be toggled to read-only public LAN kiosks at `/d/<slug>` (with optional `?token=` and iframe support).
* **Fleet (`arcus` & `tend` over SSH)**: manage Arch and Debian/Ubuntu machines running [`arcus`](https://github.com/grunclepug/arcus) and [`tend`](https://github.com/grunclepug/tend) from **Fleet** (`/fleet`) and the shared **Arcus** tab inside Rack Studio. Hosts default to read-only status, doctor, fetch, pending-update checks, and secret-safe diff previews; opted-in hosts support reviewed `-plan-hash`-bound remote apply, fast-forward dot merges, full or no-package system updates, configured service restarts, and a deduplicated Fleet-wide Pending AUR Review queue (diff inspection, on-demand cached AI advice, and typed-name approval via [`aurlock`](https://github.com/grunclepug/aurlock)).
* **Hardened session auth, idle lock, 2FA & audit log**: transactional first-run setup, PBKDF2-SHA256 administrator login, automatic idle session locking with optional quick-unlock PIN, optional RFC 6238 TOTP 2FA (inline SVG QR enrollment, single-use recovery codes, and per-action policies under `/account` for login, unlock, Fleet mutations, and security changes and database downloads), active session revocation, per-IP and per-user rate limiting, hashed `HttpOnly` session cookies, strict Content-Security-Policy, cross-origin protection, and intent-before-dispatch audit logging with entries kept for a year.
* **Backups, JSON export/import & SQLite snapshots**: one-click `VACUUM INTO` hot SQLite downloads, scheduled local snapshots with automatic retention pruning, a copy of the database before every schema upgrade, and portable secret-free JSON config export/import (atomic `merge` or `replace` with automatic pre-import safety snapshots) under **Backups** (`/backups`).
* **Single static binary**: pure Go (`CGO_ENABLED=0`), embedded `templ` views, Tailwind CSS (auto-detected x64/arm64 with pinned SHA-256 verification), vendored htmx 4.0.2, and SQLite via `modernc.org/sqlite`.

## Installation

### Requirements

* Go 1.27.5 or newer
* Make
* Chromium or Google Chrome (only for `make test-browser`)
* `ping` utility in `PATH` (only if using ICMP probes)

### Download

Each release on GitHub includes a static `backplane` binary and `sha256sums.txt`:

```sh
curl -fsSLO https://github.com/grunclepug/backplane/releases/latest/download/backplane
curl -fsSLO https://github.com/grunclepug/backplane/releases/latest/download/sha256sums.txt
sha256sum -c --ignore-missing sha256sums.txt
sudo install -m 755 backplane /usr/local/bin/backplane
```

### Build

```sh
git clone https://github.com/grunclepug/backplane.git
cd backplane
make build
sudo make install    # optional, installs to /usr/local/bin
```

### Docker Compose

```sh
git clone https://github.com/grunclepug/backplane.git
cd backplane
mkdir -p data
cp .env.example .env  # set BACKPLANE_ADDR=:8080 (or another free port)
docker compose up -d --build
```

`docker-compose.yml` defaults to `network_mode: host` so Wake-on-LAN broadcasts reach the LAN directly, bundles `iputils-ping` for ICMP probes, and runs `/backplane -healthcheck` against `/healthz`.

## Usage

Copy `.env.example` to `.env`, adjust settings as needed, and run:

```sh
cp .env.example .env
make run
```

Open `http://localhost:8080` to complete first-run administrator setup (or sign in if `BACKPLANE_ADMIN_USER` and `BACKPLANE_ADMIN_PASSWORD` are set). To try the built-in live simulator on an empty database, pass `-demo`:

```sh
backplane -demo               # seed sample 24U rack & live simulator on an empty DB
backplane -version            # print the version and exit
backplane -addr :9090         # override listen address
backplane -db /path/to/bp.db  # override SQLite database path
```

### Configuration

Settings are read from environment variables, loaded from `-env` (default `.env`) if present. Existing environment variables take precedence. Boolean values are strictly parsed (`true`/`false`/`1`/`0`).

| Variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `BACKPLANE_ADDR` | `-addr` | `:8080` | HTTP listen address |
| `BACKPLANE_DB_PATH` | `-db` | `data/backplane.db` | SQLite database file path (a plain path; `:memory:` and `file:` URIs are rejected) |
| `BACKPLANE_LOG_LEVEL` | | `info` | Log verbosity (`debug`, `info`, `warn`, `error`) |
| `BACKPLANE_SECURE_COOKIES` | | `false` | Set `Secure` attribute on session cookies (enable behind HTTPS) |
| `BACKPLANE_SESSION_TTL` | | `168h` | Browser session lifetime |
| `BACKPLANE_ADMIN_USER` | | | Optional bootstrap admin username on an empty database |
| `BACKPLANE_ADMIN_PASSWORD` | | | Optional bootstrap admin password (minimum 8 characters) |
| `BACKPLANE_POLL_INTERVAL` | | `15s` | Default polling interval for external integrations |
| `BACKPLANE_PROBE_INTERVAL` | | `30s` | Default interval for health probes |
| `BACKPLANE_PROBE_TIMEOUT` | | `5s` | Timeout per health probe execution |
| `BACKPLANE_HISTORY_RETENTION` | | `168h` | Retention window for probe latency history |
| `BACKPLANE_DEMO_SEED` | `-demo` | `false` | Seed a sample rack and simulator feed on an empty database |
| `BACKPLANE_BACKUP_DIR` | | `<db-dir>/backups` | Directory for scheduled and manual local SQLite snapshots |
| `BACKPLANE_BACKUP_INTERVAL` | | `24h` | Scheduled SQLite snapshot interval (`0` disables; minimum `5m`) |
| `BACKPLANE_BACKUP_KEEP` | | `7` | Number of local SQLite snapshots retained after pruning (`1`–`365`) |
| `BACKPLANE_SSH_KEY_PATH` | | | Path to Backplane's SSH private key for Fleet hosts (empty disables Fleet SSH) |
| `BACKPLANE_SSH_KNOWN_HOSTS` | | | Path to OpenSSH `known_hosts` file (required whenever `BACKPLANE_SSH_KEY_PATH` is set) |
| `BACKPLANE_SSH_DIAL_TIMEOUT` | | `10s` | Timeout for SSH TCP dial, handshake, and remote command start |
| `BACKPLANE_FLEET_POLL_INTERVAL` | | `0` | Periodic background `arcus status -json` interval (`0` disables; minimum `1m`) |
| `BACKPLANE_FLEET_READ_CONCURRENCY` | | `4` | Maximum concurrent read-only Fleet SSH jobs (updates run on up to 4 hosts at once, and never twice on the same host) |
| `BACKPLANE_TRUSTED_PROXIES` | | | Optional comma-separated trusted reverse-proxy IPs/CIDRs for `X-Forwarded-For` rate-limit extraction |
| `BACKPLANE_INSECURE_LOCAL_FLEET` | | `false` | Dev-only override allowing remote Fleet mutations without `BACKPLANE_SECURE_COOKIES=true` (never use in production) |
| | `-env` | `.env` | Path to optional `.env` file |
| | `-reset-2fa <username>` | | CLI break-glass reset of administrator 2FA and active sessions for `<username>`, then exit |
| | `-healthcheck` | | Probe the running instance's `/healthz` endpoint and exit `0` if healthy |
| | `-version` | | Print version and exit |

## Fleet (`arcus` & `tend`) & Security Model

Backplane can monitor and operate Linux hosts running [`arcus`](https://github.com/grunclepug/arcus) and [`tend`](https://github.com/grunclepug/tend) over SSH using pure-Go `golang.org/x/crypto/ssh`:

* **Trust model**: Enabling **Allow Remote Apply** on a managed host paired with the `arcus` or `tend` AUR `sudoers` rules grants Backplane **root-equivalent execution** on that host (the same trust class as Ansible, Salt, or root SSH). Managed hosts default to **plan-only / read-only** (`allow_remote_apply = false`), where Backplane runs status, doctor, fetch, pending-update checks, and diff previews and renders validated copyable `ssh -t` commands to run interactively.
* **Mutation gates**: Enabling remote apply or running any remote mutation requires an unlocked administrator session, per-host `allow_remote_apply` opt-in, an inline TOTP code when **Fleet mutations** 2FA is enabled under `/account`, and HTTPS transport (`BACKPLANE_SECURE_COOKIES=true`; `BACKPLANE_INSECURE_LOCAL_FLEET=true` is strictly for local development). In addition:
  * **`Merge & Plan`** requires a tracked `dot` repository recorded by `Check` and pins the exact commit SHA from this host's latest succeeded `Fetch` (verifying expected branch and clean tree; runs as the SSH user without requiring `sudo_ready` or a prior plan hash).
  * **`Apply` / `on` / `off` / `rollback` / batch apply** additionally require a verified `sudo_ready` probe, a clean tracked `dot` repository, a non-interactive plan, and a freshly reviewed single-use `-plan-hash`.
  * **System updates (`tend`) & AUR review**: hosts with `/usr/bin/tend` (package-managed, e.g. Arch own-build) or `/usr/local/bin/tend` (standalone release, e.g. Debian/Ubuntu) report pending OS/AUR updates, advisories (`.pacnew`/`.dpkg-dist`, rebuilds, reboot-required, watched user service drift), and support **Full Update** (pinned to a `dot` commit; `arcus` applies only routine changes and holds the rest, unless you confirm a specific preview), **Update (no packages)**, and per-service **Restart** actions. Clean-bump AUR auto-approval (`allow_auto_approve_clean_aur`) is explicit per-host opt-in, defaults to off (and resets on backup import or SSH target change), and propagates approvals fleet-wide through `dot`. Non-clean or flagged AUR updates appear in the deduplicated **Pending AUR Review** card with diff inspection, on-demand cached AI advice, and typed package-name approval (disabled on truncated diffs in favor of copyable `ssh -t`).
* **SSH key & `known_hosts`**: Set both `BACKPLANE_SSH_KEY_PATH` (dedicated service key, mounted read-only under `/ssh` in `docker-compose.yml` with mode `0600`) and `BACKPLANE_SSH_KNOWN_HOSTS`. Backplane never performs trust-on-first-use; verify each host's public key fingerprint out-of-band against a trusted source before adding it to `known_hosts`. Because `golang.org/x/crypto/ssh` connects directly over TCP to each host's address and port, **`~/.ssh/config` and `ProxyJump` are not used** — managed hosts must be directly reachable over LAN, VPN, or Tailscale.
* **Remote host setup**: Install `arcus` at `/usr/local/bin/arcus` and optionally `tend` at `/usr/bin/tend` (package-managed) or `/usr/local/bin/tend` (standalone), and grant passwordless sudo only for the explicit `exec-system` operations matching the installed path on hosts where you want remote mutations:

```sudoers
# arcus remote apply
<ssh_user> ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system -stage *

# tend — Arch package-managed (/usr/bin/tend): repo upgrades only
<ssh_user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op probe
<ssh_user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-upgrade

# tend — Arch optional remote AUR installs (root-equivalent; opted-in hosts only)
<ssh_user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-deps -- *
<ssh_user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-install-aur -- *
<ssh_user> ALL=(root) NOPASSWD: /usr/bin/tend exec-system -proto 1 -op pacman-remove -- *

# tend — Debian / Ubuntu standalone (/usr/local/bin/tend): repo upgrades
<ssh_user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op probe
<ssh_user> ALL=(root) NOPASSWD: /usr/local/bin/tend exec-system -proto 1 -op apt-upgrade
```

*(On hosts running `sudo-rs` builds that reject trailing wildcards after flags, fall back to `/usr/local/bin/arcus exec-system *` — never bare `/usr/local/bin/arcus`, `/usr/bin/tend`, or `/usr/local/bin/tend`.)*
* **Reverse proxy**: Always terminate TLS in front of Backplane with `BACKPLANE_SECURE_COOKIES=true` when enabling Fleet mutations. If deploying behind a reverse proxy, set `BACKPLANE_TRUSTED_PROXIES` to the proxy's IP/CIDR so login rate limiting reads the right-most untrusted `X-Forwarded-For` hop instead of sharing one bucket across all users.

## Restoring a Backup

Scheduled and manual snapshots are complete databases in `BACKPLANE_BACKUP_DIR`. Before a new version changes the schema, Backplane also copies the database to `<db>.before-upgrade`, which the previous version can open.

To restore one, stop Backplane, then replace the database and remove its write-ahead files:

```sh
cp data/backups/backplane-snapshot-<stamp>.db data/backplane.db
rm -f data/backplane.db-wal data/backplane.db-shm
```

Keep the file owned by the user Backplane runs as, then start Backplane again. Snapshots contain API keys, webhook URLs, and the 2FA secret, so store them as carefully as a password file.

## Integrations

Configure, edit, and test integrations under **Integrations** in the web UI:

* **UniFi Network (v1 API)**: enter your console or self-hosted controller base URL (for example `https://gateway.example.local`) and an API key created under UniFi Network Settings > Integrations. Leave Site Ref blank (or enter `default`) to auto-resolve the site UUID. Because official v1 omits per-port PoE wattage and switch-port client mappings, you may optionally configure local controller credentials to enrich ports with live PoE watts, custom port names, VLANs, and connected clients.
* **Proxmox VE**: enter your Proxmox base URL (for example `https://pve.example.local:8006`), token ID in Username (`user@pam!tokenname`), and token secret in API Key. Uses `/cluster/resources` for cluster-aware node/VM/LXC discovery (filtering templates) and polls task UPIDs to confirm guest start, graceful shutdown, force stop, and reboot.
* **TrueNAS (25.04+ / 25.10+)**: enter an `https://` or `wss://` URL (for example `https://nas.example.local`), optional Username (`auth.login_ex`), and an API key. Plain `http://`/`ws://` is refused because TrueNAS 25.04+ revokes plaintext API keys. Read-only host info, ZFS pool health/capacity, and active alerts of level Warning or higher via WebSocket JSON-RPC 2.0 (`/api/current`).
* **Prometheus / `node_exporter` (`/metrics`)**: enter an exporter base URL (for example `http://host.example.local:9100`, auto-appends `/metrics` if omitted), with optional HTTP Basic Auth (`Username` + `API key`) or Bearer token (`API key` only). Works with `node_exporter` and Telegraf's `outputs.prometheus_client`.
* **SNMP (`v2c` / `v3`)**: enter a host or `host:161`. Choose `SNMPv2c` (community string in `API key`, defaults to `public`) or `SNMPv3` (USM username, auth protocol/passphrase, and privacy protocol/passphrase) under **SNMP v2c / v3 options**. Polls system identity, CPU/RAM, temperatures, physical interfaces (`ifXTable` 64-bit counters), PoE (`POWER-ETHERNET-MIB`), LLDP neighbors (`LLDP-MIB`), fixed disks, and UPS telemetry (`UPS-MIB`).

## Public Kiosk Dashboards

New dashboards start **Private** by default. Any dashboard under **Dashboards** can be explicitly toggled to **Public Kiosk** so a dedicated LAN rack monitor, wall display, or iframe can open `/d/<slug>` with full read-only telemetry and no credentials. Optionally set an access token to require `/d/<slug>?token=<value>`. Public routes are strictly read-only, never render control buttons, stream topic-scoped SSE updates with automatic fallback polling, and immediately disconnect if made private or token-rotated.

## Development

```sh
make run           # generate assets and run locally as version dev
make test          # run all tests with -race
make fmt           # format Go and templ files
make lint          # run go vet and staticcheck
make build         # build static bin/backplane
make test-browser  # run headless Chromium tests via chromedp (set CHROME_BIN to pick the browser)
make clean         # remove bin/ and generated assets
```

htmx 4.0.2 is vendored in `assets/htmx.min.js`, and IBM Plex Sans / IBM Plex Mono (OFL-1.1) subsets are vendored in `assets/fonts/`. The Tailwind CSS standalone CLI is downloaded into `tools/` by `make generate` with architecture detection and SHA-256 verification.

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
