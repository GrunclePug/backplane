# backplane

Keeps your homelab machines up to date, and shows your racks, network and services live.

![The home page: two update buttons, the decisions that are left, and the racks with a button on each machine](docs/home.png)

![The rack studio](docs/rack-studio.png)

## Overview

`backplane` is one place to look after a homelab. It keeps your Linux machines up to date over SSH and only asks when it needs a decision. It also shows your racks, cables, addresses and services with live data from UniFi Network, Proxmox VE, TrueNAS, Pi-hole, Prometheus and SNMP, and can act on them, for example power-cycle a PoE port or restart a VM. It ships as a single static pure-Go binary with embedded assets and SQLite persistence.

## Features

* **Machines that stay up to date**: **Update all** or **Update safe** (servers only) for many at once, a button on each machine, and nightly updates and restarts for those that are always on, using [`arcus`](https://github.com/grunclepug/arcus) and [`tend`](https://github.com/grunclepug/tend) over SSH.
* **A home page that shows your racks**: every machine sits where it stands, with its state and its update button, next to the few decisions that need you.
* **Reviews that count for every machine**: AUR changes show their diff, warnings and optional AI advice before you approve them once for all machines with [`aurlock`](https://github.com/grunclepug/aurlock).
* **Interactive rack studio**: three-pane front, rear, and split front/rear U-elevation bench with multi-U drag-and-drop smart swap/reflow (including 1U nudging and full-depth rail preservation), top-anchored smart height resizing, resizable **rack monitors** and **rack shelves** that host attached/mounted child devices (e.g., Raspberry Pi behind a monitor or ISP modem on a shelf with clickable patchable ports and live telemetry), click-to-mount empty slots, searchable hardware palette with a custom template builder, zoom, keyboard shortcuts (`F`/`R`/`S`, `C`, `P`, `/`, `Esc`), and power/weight/space rollups.
* **Rack power**: the rated watts of a rack against its budget, next to what its PDUs, plugs and UPSes (`UPS-MIB`) measure right now.
* **Power supplies**: plug each power supply of a device into an outlet of a PDU or UPS. The rack warns when both hang on the same one, and switching an outlet off says first which devices lose power. It asks for a 2FA code only if you turned that on for changes to machines and devices.
* **Network map**: how everything is connected, from the gateway outwards, drawn from the cables in your racks and what UniFi and SNMP switches report, with speeds, links that are down and links that still miss a cable.
* **Rack pictures**: save the front, the rear or both sides of a rack or blueprint as a standalone SVG or a PNG for documents and printing, with or without the cables, and without live data or addresses.
* **In-place live updates**: SSE signals re-render the home page, rack elevations, and inspectors with htmx morph swaps, so port LEDs, PoE badges, LCM screens, CPU/RAM bars, and probe status dots update in place without resetting zoom, selection, drag state, or patch mode.
* **Live patch cabling**: interactive rubber-band Bezier cable patching between physical ports with one-cable-per-port validation, a check that keeps power and data apart, one-click LLDP-discovered cable suggestions, hover cable tracing, and instant port hover telemetry cards (including SFP optical DOM RX/TX dBm and LLDP neighbors).
* **Deep UniFi Network integration (vendor-neutral core)**: paginated official UniFi Network Integration API v1 (`X-API-Key`, auto-detecting both UniFi OS `/proxy/network/integration/v1` and self-hosted `/integration/v1` controllers) with networks/VLANs→IPAM sync, WAN uplinks, Wi-Fi broadcasts, client reconnect/block, device Locate LED, and PoE port power-cycling. Adding optional local controller credentials unlocks per-port PoE watts, SFP optical DOM metrics, LLDP neighbor cable suggestions, AP radio utilization, `USP-Plug`/`USP-PDU-Pro` live metered power outlets (cycle & on/off), PoE/port admin toggles, and real-time WebSocket event push (`/wss/s/{site}/events`). Every feature uses vendor-neutral core capabilities so non-UniFi hardware stays first-class.
* **Unified Clients explorer (`/clients`)**: searchable wired and wireless client inventory across all network integrations with SSID, signal dBm, throughput, audited Reconnect/Block controls, and one-click jump links directly to the rack switch port.
* **Proxmox VE & TrueNAS (25.10+)**: cluster-aware Proxmox VE `/cluster/resources` discovery, guest IP lookup, verified UPID task polling for VM/LXC start, graceful shutdown, force stop, and reboot; pure-Go stdlib WebSocket JSON-RPC 2.0 (`wss:///api/current`) for TrueNAS 25.04+/25.10+ ZFS pools, alerts and the containers of its apps; plus subnet-aware Wake-on-LAN.
* **Prometheus `/metrics` (`node_exporter` / Telegraf) & SNMP (`v2c` / `v3`)**: zero-dependency pure-Go OpenMetrics `/metrics` scraper (CPU, RAM, hwmon temperatures, physical NIC speeds/bps/MACs, mounted disks) and pure-Go SNMPv2c & SNMPv3 USM (`MD5`/`SHA1`/`SHA224`/`SHA256`/`SHA384`/`SHA512` + `AES128`/`AES192`/`AES256`/`DES`) poller for non-UniFi switches, routers/firewalls, UPSes, PDUs, and `snmpd` hosts (`IF-MIB`/`ifXTable`, `POWER-ETHERNET-MIB`, `LLDP-MIB`, `HOST-RESOURCES-MIB`, `UCD-SNMP-MIB`, `LM-SENSORS-MIB`, `UPS-MIB`).
* **Containers**: which containers run on your Docker machines and in the apps of TrueNAS, with their health, image and published ports, on the page of the machine, in the rack and as a dashboard tile.
* **Opt-in live simulator**: pass `-demo` (or set `BACKPLANE_DEMO_SEED=true`) on an empty database to seed a sample 24U rack and simulated live telemetry using RFC 5737 documentation addresses.
* **Site-scoped IPAM & VLANs**: numeric IPv4/IPv6 sorting, one-click next free address that skips those in use, in-place editing, live conflict detection without overwriting static/reserved allocations, and site-scoped reconciliation from live inventory.
* **Local DNS and DHCP from Pi-hole 6**: every address and rack device shows the local DNS names that lead to it, and a network says where DNS or a DHCP lease contradicts its list. Backplane only reads and never changes anything in Pi-hole.
* **Health probes & incident alerting**: hybrid ICMP, TCP, and HTTP monitors with optional self-signed TLS skip, consecutive-failure flap damping, device-linked health badges in the rack elevation, and incidents for failed probes, unreachable integrations, offline devices, unhealthy storage pools, and TrueNAS's own warnings. The navigation shows how many are open. Discord or generic JSON webhooks are queued on disk and retried for up to a day, so an outage or restart doesn't lose them. After every night, one message names the new decisions that wait on the home page.
* **Custom & public LAN kiosk dashboards**: compose live rack elevations, switch port strips, metric tiles with editable warning/danger thresholds, probe groups, containers, IPAM summaries, and editable quick-link cards. Dashboards are private until you let them be seen without signing in, at `/d/<slug>` (with optional `?token=` and iframe support).
* **Hardened session auth, idle lock, 2FA & audit log**: transactional first-run setup, PBKDF2-SHA256 administrator login, automatic idle session locking with optional quick-unlock PIN, optional RFC 6238 TOTP 2FA (inline SVG QR enrollment, single-use recovery codes, and per-action policies under `/account` for login, unlock, changes to machines and devices, and security changes and database downloads), active session revocation, per-IP and per-user rate limiting, hashed `HttpOnly` session cookies, strict Content-Security-Policy, cross-origin protection, and intent-before-dispatch audit logging with entries kept for a year.
* **JSON API & MCP server**: scripts read racks, networks, monitors and machines with a token you can revoke, and `backplane mcp` offers the same to programs that speak the Model Context Protocol. Nothing in it can change a machine.
* **Backups, JSON export/import & SQLite snapshots**: one-click `VACUUM INTO` hot SQLite downloads, scheduled local snapshots with automatic retention pruning, a copy of the database before every schema upgrade, and portable JSON config export/import without passwords and API keys (atomic `merge` or `replace` with automatic pre-import safety snapshots) under **Backups** (`/backups`).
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

Signing in opens the home page. The navigation has Home, Racks and Settings, and adds Clients, Dashboards, Networks and Monitors once there is something in them. Settings leads to everything else, such as integrations, backups and your account.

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
| `BACKPLANE_HISTORY_RETENTION` | | `168h` | How long probe history and finished jobs are kept |
| `BACKPLANE_DEMO_SEED` | `-demo` | `false` | Seed a sample rack and simulator feed on an empty database |
| `BACKPLANE_BACKUP_DIR` | | `<db-dir>/backups` | Directory for scheduled and manual local SQLite snapshots |
| `BACKPLANE_BACKUP_INTERVAL` | | `24h` | Scheduled SQLite snapshot interval (`0` disables; minimum `5m`) |
| `BACKPLANE_BACKUP_KEEP` | | `7` | Number of local SQLite snapshots retained after pruning (`1`–`365`) |
| `BACKPLANE_SSH_KEY_PATH` | | | Path to Backplane's SSH private key for your machines (empty turns checks and updates off) |
| `BACKPLANE_SSH_KNOWN_HOSTS` | | | Optional path to an OpenSSH `known_hosts` file, for machines whose host key Backplane hasn't saved yet |
| `BACKPLANE_SSH_DIAL_TIMEOUT` | | `10s` | Timeout for SSH TCP dial, handshake, and remote command start |
| `BACKPLANE_FLEET_POLL_INTERVAL` | | `1h` | How often machines are checked in the background (`0` disables; minimum `1m`) |
| `BACKPLANE_FLEET_UPDATE_AT` | | `04:00` | When nightly updates and restarts start, as a 24-hour time |
| `TZ` | | system | Time zone of the nightly window and of the times on the home page (in Docker it is UTC unless you set this, for example to `Europe/Paris`) |
| `BACKPLANE_FLEET_READ_CONCURRENCY` | | `4` | How many machines are checked at once (updates run on up to 4 machines at once) |
| `BACKPLANE_TRUSTED_PROXIES` | | | Optional comma-separated trusted reverse-proxy IPs/CIDRs for `X-Forwarded-For` rate-limit extraction |
| `BACKPLANE_INSECURE_LOCAL_FLEET` | | `false` | Dev-only override that lets Backplane change machines without `BACKPLANE_SECURE_COOKIES=true` (never use in production) |
| | `-env` | `.env` | Path to optional `.env` file |
| | `-reset-2fa <username>` | | CLI break-glass reset of administrator 2FA, active sessions and API tokens for `<username>`, then exit |
| `BACKPLANE_URL` | `--url` | | Only for `backplane mcp`, which doesn't read `.env`: address of the running Backplane |
| `BACKPLANE_TOKEN` | | | Only for `backplane mcp`, which doesn't read `.env`: API token |
| | `-healthcheck` | | Probe the running instance's `/healthz` endpoint and exit `0` if healthy |
| | `-version` | | Print version and exit |

## Keeping Machines Updated

Backplane updates Arch, Debian and Ubuntu machines over SSH. It runs `tend`, which installs OS packages and, where its config says so, gets the latest dotfiles, applies routine `arcus` steps, installs approved AUR updates and runs steps of your own. Proxmox VE hosts are checked, but you update them by hand with `pveupgrade`.

### Home Page

Two large buttons update many machines at once. Each names the machines with updates, and those it checks first because none were known:

* **Update all** updates every machine that can be updated right now. Each one looks for new updates first and installs what it finds, so that includes machines where the last check found none.
* **Update safe** does the same but leaves out laptops and desktops, so nothing changes on a computer you may be sitting at. Without any of those there is only **Update all**.

A machine is a laptop or a desktop if one of its tags or the name of its `arcus` profile has the word `laptop` or `desktop` in it, like `work-laptop` (`notebook`, `pc` and `workstation` work too). The tag `server` makes it a server whatever its profile says. You set tags in the machine's settings.

Below the buttons are the decisions that are left, most urgent first:

| Decision | What you can do |
| --- | --- |
| A problem, such as a failed update or a service that is down | **I'm on it** takes it off the list until it ends or gets worse |
| Contact was lost during a change | **Check again**, or **Mark as settled** if a check can't tell how it ended |
| A machine can't be checked or updated, for example because it was reinstalled or `tend` is missing | **Connect again** where that puts it right. Otherwise fix the reason it gives, then **Check again** |
| Dotfiles with unsaved, unpushed or diverged changes | See the files, and copy the command that opens them |
| Setup changes that `arcus` marks for review | **See the changes** opens a fresh preview, which you can apply |
| An AUR change | **See the change** shows the diff, with **Approve** below it |
| A service that runs an old version | **Restart** |
| A new version of TrueNAS or Proxmox VE | **Open TrueNAS** or **Open Proxmox** leads to the page that installs it |

Next to them are your racks, drawn from the front with what you mounted in the [rack studio](#features). Each machine has its state and its own **Update** button. A machine belongs to the rack device of the same name, or to the one you choose in its settings, and a [virtual machine](#virtual-machines) is shown under its host. Laptops, desktops and everything without a place in a rack stand below. A rack where nothing is connected, such as a plan, is left out. Click a machine for its last check, update and restart, and for the switches of the night. **Details** leads to its page, with its packages, dotfiles, planned setup changes, modules, Doctor findings, jobs and settings.

**Refresh** below the headline checks every machine, TrueNAS and Proxmox VE right away, without changing anything. Otherwise every machine is checked once an hour (`BACKPLANE_FLEET_POLL_INTERVAL`). One that is off is tried every minute and checked as soon as it answers. With the interval at `0`, only you and nightly updates start checks.

### TrueNAS and Proxmox VE

These install their updates themselves, so Backplane only says when one is out. The home page shows every connected TrueNAS and Proxmox VE node in its place in the rack, or below the racks. Click one for the link to its update page and **Check again**. Backplane asks them every 30 minutes.

* **TrueNAS**: needs version 25.10 or newer, and follows the update profile you chose there.
* **Proxmox VE**: a new release, such as 9.2 to 9.3, is a decision. So is a newer kernel on a node that has been up for 30 days. Other packages are only mentioned on the line. The list Proxmox gives leaves out Debian's own packages, so Backplane never calls a node up to date.
* A new major version of Proxmox VE, such as 9 to 10, isn't announced, because it needs other package sources first.

[Integrations](#integrations) names the role each key needs.

### Virtual Machines

If a machine is a virtual machine or container on Proxmox VE, choose it under **Runs on** in the machine's settings. Its page then shows the live state, the node it runs on, processor, memory and address, with buttons to start, reboot and stop it. In the rack studio, the guests of a node name the machine behind them and what it needs.

* The link is to the ID in the Proxmox VE cluster, so the machine moves to the right rack by itself when the guest moves to another node.
* A machine without a link is still shown under its host if the guest has the same name.
* A stopped guest is shown as stopped, and its machine can't be updated until it runs again. With **Update every night** on, it still counts as a machine that can't be reached.
* While Backplane updates or changes a linked machine, its guest can't be stopped or rebooted from here.
* The buttons go through Proxmox VE, not SSH, so they work without HTTPS and without remote apply for the machine. Here and in the rack studio, they ask for a code only if you turned on 2FA for changes to machines and devices.
* If Proxmox VE doesn't answer, the last known state is shown as old. Removing the integration only unlinks the machine.

### Updating

An update starts at the click, whichever button you use. It asks for a code only if you turned on 2FA for changes to machines and devices.

* If the dotfiles have unsaved or unpushed changes, or can't be fetched, only OS packages are updated.
* `arcus` steps that need a review, and AUR changes you haven't approved, are left out.
* An update from a click never restarts a machine. The home page names those that finish updating with a restart, and [the night](#every-night) can do that.

### Every Night

Turn on **Update every night** for machines that are always on. From 04:00 (`BACKPLANE_FLEET_UPDATE_AT`, in the time zone `TZ`), Backplane has three hours to check each of them and update it once. The home page names the servers that could do this but don't.

* The same rules apply as for a click. Clean AUR version bumps are included if the machine approves them automatically, which is a setting on its page.
* A machine that is off or busy is tried again every ten minutes. If the window closes first, it waits for the next night or for a click.
* An update you start during the window is the one for that night.
* If the dotfiles can't be fetched, it keeps trying for the first hour before it updates the packages alone.
* The machine Backplane runs on goes last, because its update may restart Backplane. It gets the tag `controller` when it runs the line from **Add a machine** or **Connect again**.
* The switch turns itself off when you disallow remote apply or change the machine's SSH target.

**Restarts.** Some updates, such as a new kernel, only count after a restart. **Restart at night when an update needs it** is a switch of its own, for machines nobody sits at. It can't be turned on for laptops, desktops and Proxmox VE. Once the updates of the night are done, Backplane asks these machines one after the other, and the one it runs on last.

* The machine needs systemd 254 or newer, as in Debian 13 and Ubuntu 24.04, and `tend` 0.7.0 or newer.
* The machine has the last word. `tend` restarts it only if its own file `/etc/tend/reboot.toml` allows that, and if none of the [checks](https://github.com/grunclepug/tend#restarting-the-machine) in that file says that something important is running. A busy machine is asked again every half hour, and then the next night.
* The next machine waits until the last one is back, needs no restart any more, and has had seven minutes to start its services. Until it's back, and for five minutes after that, no monitor opens a new problem, because what runs on that machine is gone for a moment.
* If a machine isn't back within ten minutes, an alert goes out and no other machine restarts until a check finds that one in order. Backplane doesn't try it a second time by itself.
* A machine whose last update failed isn't restarted.
* After a week without the restart it needs, the home page says what holds it back.

A failed update, a night without one, and a machine with the switch on that can't be reached or checked for an hour each open an incident. It shows on the home page, goes to your webhooks, and closes by itself when the problem is gone. If Backplane's own machine doesn't come back from its restart, nothing is left to tell you, so let something on another machine watch Backplane.

**One message a day.** When the night is over (at 07:00 by default), each webhook gets one message with the decisions that are new since the last one, for example an AUR change to look at or a new version of TrueNAS. Problems aren't in it, because they sent their alert at once, and neither are updates that only wait for a click. If nothing is new, there is no message. Every notification ends with a link to the home page. A webhook that you added before this existed gets the link once you press **Test**.

### AUR Changes

A change waits for you if it does more than raise the version, has warnings, or if the machine doesn't approve clean version bumps automatically. Your approval is pushed with the dotfiles, so it counts for every machine, and the next update installs the package. A diff that is too large to show in full can't be approved here. Backplane shows the command to review it over SSH instead.

### Adding a Machine

Once, for the first machine: create an SSH key for Backplane with `mkdir -p ssh && ssh-keygen -t ed25519 -N '' -f ssh/id_ed25519`, and set `BACKPLANE_SSH_KEY_PATH` to it. In Docker, mount it as `docker-compose.yml` shows. Backplane also has to be served over HTTPS (`BACKPLANE_SECURE_COOKIES=true`).

Then choose **Add a machine** on the home page, and run the line it shows on the machine:

```sh
curl -fsS https://backplane.example/join | sudo sh -s -- https://backplane.example <code>
```

The code works once, for 15 minutes. A fresh Debian may need `apt install curl sudo` first. The machine then shows up on the home page with its first check running.

Tick **Look after it at night** first if nobody sits at the machine. The same line then turns on nightly updates and restarts, and writes `/etc/tend/reboot.toml`. Put into the text field what a restart has to wait for, or leave it empty:

```toml
enabled = true

[[busy]]
name = "backup"
run  = ["sh", "-c", "systemctl show -P ActiveState backup | grep -qxE 'inactive|failed'"]
```

Each check is a command that `tend` runs before a restart, as the account Backplane uses. On Debian and Ubuntu, that is `backplane`, which is in no group and can't read the files of others. If the command fails or takes too long, the machine counts as busy, so run it once as that account. An empty field never changes a file that is there already, and a new text keeps the old file next to it.

This works on Debian and Ubuntu without `arcus`, and on Arch with `arcus` (in `/usr/bin` or `/usr/local/bin`) and a package of `tend`, on x86_64. The script asks Backplane whether the machine may join, and then changes four things, or five with the tick:

| | Debian and Ubuntu | Arch with `arcus` |
| --- | --- | --- |
| Account | a system user `backplane` with the home `/var/lib/backplane` | none, it uses the login that ran `sudo` |
| SSH | one line for Backplane's key in `authorized_keys`, which lets it start `tend gate` and nothing else, or marked `restrict` where `tend` has no gate yet | the same |
| `tend` | `/usr/local/bin/tend`, in the version this Backplane was built for | none, it comes from its package |
| sudo | `/etc/sudoers.d/zz-backplane`: the normal package upgrade, the list of Docker's containers, and a restart if [the machine allows it](https://github.com/grunclepug/tend#restarting-the-machine) | the same file: also AUR packages and setup changes by `arcus` |
| Only with the tick | `/etc/tend/reboot.toml` | the same |

At the end it prints how to undo this. To read it first, open `/join` in a browser.

**Connect again** in the settings of a machine shows such a line for a machine Backplane already knows. Use it after you reinstalled the machine, to update `tend` on Debian and Ubuntu, to limit the key of a machine you added before `tend` had `tend gate`, to set up the nights, or to repair any of these things. Use it too when `arcus` has moved from `/usr/local/bin` to `/usr/bin`, where its package puts it: Backplane finds it there, but the sudo rule still names the old path. Limits you added to the key's line by hand, `from=` and `expiry-time=`, stay, and the script names other options that get lost. It stops before it changes anything if it finds a mistake in that line, or if several lines have the key with different limits. If Backplane can't sign in afterwards, the script puts the old `authorized_keys` back. The machine keeps its name, history and settings.

Backplane signs in at the address the machine had when it was added, which you can change in its settings. It doesn't read `~/.ssh/config`, so `ProxyJump` and host aliases don't work. It only accepts the host key it has saved for that machine. `BACKPLANE_SSH_KNOWN_HOSTS` is for machines you added before Backplane saved host keys. Keep that file as long as you may go back to an older version, which needs it and can't reach machines that were added later.

### Containers

Backplane lists the containers of every machine where Docker runs, with their state, image, published ports and Compose project. You find them on the page of the machine, on its device in the rack, on the Proxmox VE node that runs it as a guest, and on a dashboard tile. They are read every five minutes, unless `BACKPLANE_FLEET_POLL_INTERVAL` is `0`: then only after a check.

* `tend containers` reads one fixed list as root and gives it to Backplane over SSH. The account doesn't join the group `docker`, because that would let it do anything on the machine, and Docker needs no open port.
* It never starts Docker. If Docker or the machine stops, its last containers show as not seen lately.
* It needs `tend` 0.7.0 or newer on the machine. Machines you added before this existed say so on their page until you **Connect again**.
* Podman and rootless Docker aren't read.

### Security

* **What the SSH key can do**: where `tend` has it, the key only starts [`tend gate`](https://github.com/grunclepug/tend#limiting-an-ssh-key), which lets through the commands Backplane sends and refuses a shell, file copies and everything else. Whoever has the key can still do what Backplane can: update packages, pull the dotfiles that are on their upstream, approve AUR changes, switch `arcus` modules, and restart a machine whose own file `/etc/tend/reboot.toml` allows it. With an older `tend`, the key has a shell, and the script that adds the machine says so.
* **What the account can do**: on Arch with `arcus`, the sudo rules let the login do anything root can. On Debian and Ubuntu, they only let it start the normal package upgrade, list Docker's containers, and restart a machine whose own file `/etc/tend/reboot.toml` allows it.
* **Adding machines**: making a code needs the same permission as any other change. The code is the only secret in the line. A new line for one machine can't change another one.
* **Changes**: every change needs HTTPS (`BACKPLANE_SECURE_COOKIES=true`), remote apply for that machine, and an unlocked session, plus a 2FA code if you turned that on. Commands to devices, virtual machines and clients, like turning a port off, work without HTTPS but ask for the same code. Nightly updates and restarts have no session: they rest on the switches of the machine and can do nothing else. All changes are in the audit log.
* **Setup changes**: applying a preview runs exactly the plan you saw, once. If the machine or its dotfiles changed since, you need a new preview.
* **Reverse proxy**: terminate TLS in front of Backplane, and set `BACKPLANE_TRUSTED_PROXIES` to the proxy's address so that login rate limits count each client on its own. The proxy has to pass on the `Host` header, because the line that adds a machine and the links in notifications use it.

## Restoring a Backup

The JSON export leaves passwords and keys out. The addresses that Backplane checks are in it without their sign-in, query and fragment, and links without their sign-in. A key in the path of an address or in the query of a link stays in, because nothing tells it apart. A monitor whose address had to be shortened comes back paused: complete its address, save it, then press **Resume**.

Scheduled and manual snapshots are complete databases in `BACKPLANE_BACKUP_DIR`. Before a new version changes the schema, Backplane also copies the database to `<db>.before-upgrade`, which the previous version can open.

To restore one, stop Backplane, then replace the database and remove its write-ahead files:

```sh
cp data/backups/backplane-snapshot-<stamp>.db data/backplane.db
rm -f data/backplane.db-wal data/backplane.db-shm
```

Keep the file owned by the user Backplane runs as, then start Backplane again. Snapshots contain API keys, webhook URLs, and the 2FA secret, so store them as carefully as a password file. API tokens that you revoked after the snapshot was made work again, so revoke them once more.

## Integrations

Configure, edit, and test integrations under **Settings**, **Integrations**:

* **UniFi Network (v1 API)**: enter your console or self-hosted controller base URL (for example `https://gateway.example.local`) and an API key created under UniFi Network Settings > Integrations. Leave the UniFi site under **More options** empty to find it by itself. Because official v1 omits per-port PoE wattage and switch-port client mappings, you may optionally configure local controller credentials to enrich ports with live PoE watts, custom port names, VLANs, and connected clients. If that login stops working, Backplane keeps showing the last connections, clients and outlets with when it last saw them, until it restarts. It doesn't count on an outlet to keep a device running unless it can read that outlet now.
* **Proxmox VE**: enter your Proxmox base URL (for example `https://pve.example.local:8006`), the token ID (`user@pam!tokenname`) and the token secret. To see updates, the token needs the role `PVEAuditor` on `/`. Uses `/cluster/resources` for cluster-aware node/VM/LXC discovery (filtering templates) and polls task UPIDs to confirm guest start, graceful shutdown, force stop, and reboot.
* **TrueNAS (25.04+ / 25.10+)**: enter an `https://` or `wss://` URL (for example `https://nas.example.local`), a user name if it needs one (`auth.login_ex`), and an API key of a user with the role Readonly Admin, which includes updates. Plain `http://`/`ws://` is refused because TrueNAS 25.04+ revokes plaintext API keys. Read-only host info, ZFS pool health/capacity, active alerts of level Warning or higher, and the containers of its apps with their state, image and published ports, via WebSocket JSON-RPC 2.0 (`/api/current`).
* **Prometheus / `node_exporter` (`/metrics`)**: enter an exporter base URL (for example `http://host.example.local:9100`, auto-appends `/metrics` if omitted), with a user name and password (HTTP Basic Auth) or only a token (Bearer) if it needs one. Works with `node_exporter` and Telegraf's `outputs.prometheus_client`.
* **SNMP (`v2c` / `v3`)**: enter a host or `host:161`. Choose `v2c` with its community (`public` if you leave it empty), or `v3` with a user name and the protocols and passphrases to sign and encrypt with. Polls system identity, CPU/RAM, temperatures, physical interfaces (`ifXTable` 64-bit counters), PoE (`POWER-ETHERNET-MIB`, shown on a port only where `BRIDGE-MIB` leaves no doubt which one it is), LLDP neighbors (`LLDP-MIB`, also used for cable suggestions), fixed disks, and UPS telemetry (`UPS-MIB`).
* **Pi-hole (6 or newer)**: enter the address of its web interface (for example `https://pihole.example.local`) and its app password. You create that in Pi-hole under Settings > Web interface / API, with the switch set to Expert. There is only one, so use the one you have if other apps already need it. It also works with 2FA on, and Pi-hole doesn't let it change settings unless you allow that there. Pi-hole's own certificate is self-signed, so leave **Accept a self-signed certificate** under **More options** on. A Pi-hole without a password needs none here. If two of them are kept the same, for example by nebula-sync, one is enough; with both, no name is shown twice. Reads the local DNS and CNAME records and the DHCP leases.

## Network Map

**Network map** on the **Racks** page shows a site as columns: gateways, then the switches behind them, then what is plugged in. It draws itself, so there is nothing to arrange. A cable that runs through patch panels is one line. That also works between two racks, when the switch reports the port, or when a device has only one cable to a panel and one link that it can be. Point at a device to see its way to the gateway, and click one that stands in a rack to open it there. The list below the map has every link with its ports, cable, speed and VLAN.

A yellow line is a link that the network reports and that has no cable in the rack yet. A dotted line isn't confirmed: it's only a cable, or whatever reported it doesn't answer now. The list says when such a link was last seen. UniFi reports the ports of its links only with a local account; with just an API key, the map knows which device each one is connected through.

## API and MCP

Scripts read Backplane under `/api/v1` with an API token. Make one under **Account** with your password, or with a two-factor code if changes to security ask for one. You see it once.

```sh
curl -H "Authorization: Bearer $BACKPLANE_TOKEN" https://backplane.example/api/v1/machines
```

| Request | Answer |
|---------|--------|
| `GET /api/v1/racks`, `/racks/{id}` | Racks with their space, power and weight; one rack with its devices, ports, drives and cables |
| `GET /api/v1/devices` | Every device, with what its integration reports right now |
| `GET /api/v1/networks`, `/networks/{id}` | Networks; one network with its addresses |
| `GET /api/v1/probes` | Monitors with their state and uptime |
| `GET /api/v1/incidents` | Open incidents |
| `GET /api/v1/integrations` | Integrations with their last sync and error |
| `GET /api/v1/machines`, `/machines/{id}` | Machines with their state and pending updates; one machine with its last jobs |
| `POST /api/v1/machines/{id}/check` | Starts a check of a machine and answers with the job |
| `POST /api/v1/machines/{id}/preview` | Asks `arcus` on a machine what it would change and answers with the job |
| `GET /api/v1/jobs/{id}` | A job, with its plan and diffs once a preview has succeeded |

* **What a token may do**: every token reads. Only one that may also preview changes gets the last three requests, because a plan can show files of the machine. No token can change a machine or your settings.
* **How long it works**: 30 days, 90 days or a year. Changing your password or running `-reset-2fa` revokes all of them. A token keeps working while Backplane is locked.
* **Answers**: lists are in `items`, and errors are `{"error": "..."}`. A machine that is being changed answers `409` to a check or preview. Asking for the same one again before it is done gives the same job. So does asking within 30 seconds after, unless Backplane has changed the machine or its settings since. Fields may be added to `v1`, but not removed. The passwords and keys that you saved in Backplane are never part of an answer. The target of a web check is only its scheme and host, because the rest can hold a key.
* **HTTPS**: a token travels with every request, so use one only over HTTPS or on a network you trust.

`backplane mcp` is a server for the [Model Context Protocol](https://modelcontextprotocol.io) on standard input and output. It asks the API of a running Backplane, so it needs the binary and a token, but not the database. Most programs that speak the protocol take a configuration like this:

```json
{
  "mcpServers": {
    "backplane": {
      "command": "backplane",
      "args": ["mcp", "--url", "https://backplane.example"],
      "env": { "BACKPLANE_TOKEN": "bp_..." }
    }
  }
}
```

Its tools are the requests above. **check_machine** and **preview_machine** wait up to two minutes for their result.

## Dashboards on a Wall

A dashboard is a page of tiles you choose under **Dashboards**. At first, only you can see it. Turn on **Show it without signing in** to open it at `/d/<slug>` on a rack monitor, a wall display or in an iframe. If you set an access token, the address needs `?token=<value>`. A public dashboard only shows things and never has a control. A tile with containers gives their names, projects and states, and which device or machine they're on if it shows several, but not their images or ports. Without a device, a tile shows those of every machine too, also ones that are in no rack. It updates live, and closes at once when you make it private again or change its token.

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

htmx 4.0.2 is vendored in `assets/htmx.min.js`, and subsets of the fonts Saira and IBM Plex Mono are vendored in `assets/fonts/` under the SIL Open Font License ([OFL.txt](assets/fonts/OFL.txt)). The Tailwind CSS standalone CLI is downloaded into `tools/` by `make generate` with architecture detection and SHA-256 verification.

## Contributing

Fork the repository and open a pull request.

## License

MIT. See [LICENSE](LICENSE).

## Author

Chad Humphries | [Website](https://grunclepug.com/) | [GitHub](https://github.com/GrunclePug) | [More projects](https://github.com/GrunclePug?tab=repositories)
