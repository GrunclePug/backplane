# backplane

A self-hosted server rack designer, live UniFi/homelab visualizer, and control plane.

## Overview

`backplane` combines an interactive 19-inch rack elevation and patch-cable designer with live hardware telemetry, IPAM, health probes, alerting, and public kiosk displays. Bind mounted rack units to UniFi Network, Proxmox VE, and TrueNAS to see real-time switch port LEDs, PoE draw, connected clients, VMs, and ZFS pool health, and execute audited actions such as PoE port power-cycles and VM power controls. It ships as a single static pure-Go binary with embedded assets and SQLite persistence.

## Features

* **Interactive rack studio**: three-pane front, rear, and split front/rear U-elevation bench with multi-U drag footprint previews, U-slot collision checks, click-to-mount empty slots, searchable hardware palette, zoom, keyboard shortcuts (`F`/`R`/`S`, `C`, `P`, `/`, `Esc`), and power/weight/space rollups.
* **Live patch cabling**: interactive rubber-band Bezier cable patching between physical ports with hover cable tracing and instant port hover telemetry cards.
* **Live UniFi Network integration**: connects to the official local UniFi Network Integration API v1 (`X-API-Key`) for real-time port link speeds, PoE wattage, connected clients per port, device telemetry, PoE port power-cycling, and device restarts.
* **Proxmox VE & TrueNAS overlays**: displays live host CPU/RAM, VMs/LXCs with start/stop/reboot actions, and ZFS pool usage/health directly in the rack inspector, plus Wake-on-LAN.
* **Built-in live simulator**: optional demo seed populates a sample 24U rack and simulated live telemetry using RFC 5737 documentation addresses so you can evaluate live LEDs and actions before connecting real credentials.
* **IPAM & VLANs**: subnet utilization bars, CIDR validation, IP allocations, and one-click reconciliation from discovered UniFi clients, UniFi devices, and Proxmox VMs.
* **Health probes & alerting**: hybrid ICMP, TCP, and HTTP monitors with 24-hour uptime percentages, latency sparklines, and Discord or generic JSON alert webhooks.
* **Custom & public kiosk dashboards**: compose live rack elevations, switch port strips, metric tiles with warning/danger thresholds, probe groups, IPAM summaries, and quick-link cards, and expose selected dashboards read-only at `/d/<slug>` without credentials for rack monitors.
* **Session auth & audit log**: PBKDF2-SHA256 administrator login, hashed `HttpOnly` session cookies, cross-origin protection, confirmation prompts, and an immutable audit log for all control actions.
* **Single static binary**: pure Go (`CGO_ENABLED=0`), embedded `templ` views, Tailwind CSS, vendored HTMX 2.0.10, and SQLite via `modernc.org/sqlite`.

## Installation

### Requirements

* Go 1.27.4 or newer
* Make
* `ping` utility in `PATH` (only if using ICMP probes)

### Build

```sh
git clone https://github.com/grunclepug/backplane.git
cd backplane
make build
sudo make install    # optional, installs to /usr/local/bin
```

## Usage

Copy `.env.example` to `.env`, adjust settings as needed, and run:

```sh
cp .env.example .env
make run
```

Open `http://localhost:8080` to complete first-run administrator setup (or sign in if `BACKPLANE_ADMIN_USER` and `BACKPLANE_ADMIN_PASSWORD` are set). When `BACKPLANE_DEMO_SEED=true`, a read-only sample wall display is immediately available without login at `http://localhost:8080/d/rack-monitor`.

```sh
backplane -version            # print the version and exit
backplane -addr :9090         # override listen address
backplane -db /path/to/bp.db  # override SQLite database path
```

### Configuration

Settings are read from environment variables, loaded from `-env` (default `.env`) if present. Existing environment variables take precedence.

| Variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `BACKPLANE_ADDR` | `-addr` | `:8080` | HTTP listen address |
| `BACKPLANE_DB_PATH` | `-db` | `data/backplane.db` | SQLite database file path |
| `BACKPLANE_LOG_LEVEL` | | `info` | Log verbosity (`debug`, `info`, `warn`, `error`) |
| `BACKPLANE_SECURE_COOKIES` | | `false` | Set `Secure` attribute on session cookies (enable behind HTTPS) |
| `BACKPLANE_SESSION_TTL` | | `168h` | Browser session lifetime |
| `BACKPLANE_ADMIN_USER` | | | Optional bootstrap admin username on an empty database |
| `BACKPLANE_ADMIN_PASSWORD` | | | Optional bootstrap admin password (minimum 8 characters) |
| `BACKPLANE_POLL_INTERVAL` | | `15s` | Default polling interval for external integrations |
| `BACKPLANE_PROBE_INTERVAL` | | `30s` | Default interval for health probes |
| `BACKPLANE_PROBE_TIMEOUT` | | `5s` | Timeout per health probe execution |
| `BACKPLANE_HISTORY_RETENTION` | | `168h` | Retention window for probe latency history |
| `BACKPLANE_DEMO_SEED` | | `true` | Seed a sample rack, simulator feed, and kiosk dashboard on an empty database |
| | `-env` | `.env` | Path to optional `.env` file |
| | `-version` | | Print version and exit |

## Integrations

Configure integrations under **Integrations** in the web UI:

* **UniFi Network (v1 API)**: enter your console base URL (for example `https://gateway.example.local`) and an API key created under UniFi Network Settings > Integrations. Leave Site Ref blank to auto-discover the default site. Supports live port LEDs, PoE wattage, connected clients, PoE port power-cycle, and device restart.
* **Proxmox VE**: enter your Proxmox base URL (for example `https://pve.example.local:8006`), token ID in Username (`user@pam!tokenname`), and token secret in API Key. Supports host/VM/LXC discovery and guest start, shutdown, stop, and reboot.
* **TrueNAS**: enter your TrueNAS base URL (for example `https://nas.example.local`) and a Bearer API key. Read-only host info, ZFS pool health/capacity, and alert counts.

## Public Kiosk Dashboards

Any dashboard under **Dashboards** can be marked **Public Kiosk** so a dedicated rack monitor or wall screen can open `/d/<slug>` with no credentials. Optionally set an access token to require `/d/<slug>?token=<value>`. Public routes are strictly read-only, never render control buttons, and stream live updates over Server-Sent Events.

## Development

```sh
make run      # generate assets and run locally as version dev
make test     # run all tests
make fmt      # format Go and templ files
make lint     # run go vet and staticcheck
make build    # build static bin/backplane
make clean    # remove bin/ and generated assets
```

HTMX 2.0.10 is vendored in `assets/htmx.min.js`, and IBM Plex Sans / IBM Plex Mono (OFL-1.1) subsets are vendored in `assets/fonts/`. The Tailwind CSS standalone CLI is downloaded into `tools/` by `make generate`.

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
