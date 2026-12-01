-- Initial schema for backplane (v0.1.0).

CREATE TABLE users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE sessions (
    token_hash  TEXT PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at  DATETIME NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    user_agent  TEXT NOT NULL DEFAULT '',
    remote_addr TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_sessions_user ON sessions(user_id);
CREATE INDEX idx_sessions_expires ON sessions(expires_at);

CREATE TABLE audit_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    actor       TEXT NOT NULL,
    action      TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_name TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'ok',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_audit_created ON audit_log(created_at DESC);

CREATE TABLE sites (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL,
    slug        TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE integrations (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id           INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name              TEXT NOT NULL,
    kind              TEXT NOT NULL, -- unifi, proxmox, truenas, demo
    base_url          TEXT NOT NULL DEFAULT '',
    site_ref          TEXT NOT NULL DEFAULT '',
    api_key           TEXT NOT NULL DEFAULT '',
    username          TEXT NOT NULL DEFAULT '',
    insecure_tls      INTEGER NOT NULL DEFAULT 0,
    enabled           INTEGER NOT NULL DEFAULT 1,
    poll_interval_sec INTEGER NOT NULL DEFAULT 15,
    last_sync_at      DATETIME,
    last_error        TEXT NOT NULL DEFAULT '',
    created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_integrations_site ON integrations(site_id);

CREATE TABLE racks (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id         INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    location        TEXT NOT NULL DEFAULT '',
    u_height        INTEGER NOT NULL DEFAULT 42,
    width_mm        INTEGER NOT NULL DEFAULT 600,
    depth_mm        INTEGER NOT NULL DEFAULT 1000,
    power_budget_w  INTEGER NOT NULL DEFAULT 1800,
    weight_limit_kg REAL NOT NULL DEFAULT 400.0,
    numbering       TEXT NOT NULL DEFAULT 'bottom_up', -- bottom_up | top_down
    notes           TEXT NOT NULL DEFAULT '',
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_racks_site ON racks(site_id);

CREATE TABLE device_templates (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    manufacturer TEXT NOT NULL,
    model        TEXT NOT NULL,
    category     TEXT NOT NULL, -- switch, gateway, server, nas, patch_panel, pdu, ups, shelf, blank, ap, other
    u_height     INTEGER NOT NULL DEFAULT 1,
    depth_mm     INTEGER NOT NULL DEFAULT 300,
    weight_kg    REAL NOT NULL DEFAULT 4.0,
    wattage_w    INTEGER NOT NULL DEFAULT 30,
    face_style   TEXT NOT NULL DEFAULT 'server_dark', -- unifi_silver, server_dark, patch_panel, pdu, ups, blank, shelf
    ports_json   TEXT NOT NULL DEFAULT '[]',
    is_builtin   INTEGER NOT NULL DEFAULT 0,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(manufacturer, model)
);

CREATE TABLE devices (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    rack_id        INTEGER NOT NULL REFERENCES racks(id) ON DELETE CASCADE,
    template_id    INTEGER REFERENCES device_templates(id) ON DELETE SET NULL,
    name           TEXT NOT NULL,
    manufacturer   TEXT NOT NULL DEFAULT '',
    model          TEXT NOT NULL DEFAULT '',
    category       TEXT NOT NULL DEFAULT 'server',
    u_position     INTEGER NOT NULL, -- lowest occupied U (1-based)
    u_height       INTEGER NOT NULL DEFAULT 1,
    face           TEXT NOT NULL DEFAULT 'front', -- front, rear, full
    depth_mm       INTEGER NOT NULL DEFAULT 300,
    weight_kg      REAL NOT NULL DEFAULT 4.0,
    wattage_w      INTEGER NOT NULL DEFAULT 30,
    face_style     TEXT NOT NULL DEFAULT 'server_dark',
    mgmt_ip        TEXT NOT NULL DEFAULT '',
    mgmt_url       TEXT NOT NULL DEFAULT '',
    mac            TEXT NOT NULL DEFAULT '',
    serial         TEXT NOT NULL DEFAULT '',
    notes          TEXT NOT NULL DEFAULT '',
    integration_id INTEGER REFERENCES integrations(id) ON DELETE SET NULL,
    external_id    TEXT NOT NULL DEFAULT '',
    created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_devices_rack ON devices(rack_id);
CREATE INDEX idx_devices_ext ON devices(integration_id, external_id);

CREATE TABLE device_ports (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id   INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    port_idx    INTEGER NOT NULL,
    name        TEXT NOT NULL,
    kind        TEXT NOT NULL DEFAULT 'rj45', -- rj45, sfp, sfp_plus, sfp28, qsfp, power, console, keystone
    poe_capable INTEGER NOT NULL DEFAULT 0,
    vlan_tag    TEXT NOT NULL DEFAULT '',
    notes       TEXT NOT NULL DEFAULT '',
    UNIQUE(device_id, port_idx)
);
CREATE INDEX idx_device_ports_dev ON device_ports(device_id);

CREATE TABLE cables (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    rack_id    INTEGER NOT NULL REFERENCES racks(id) ON DELETE CASCADE,
    port_a_id  INTEGER NOT NULL REFERENCES device_ports(id) ON DELETE CASCADE,
    port_b_id  INTEGER NOT NULL REFERENCES device_ports(id) ON DELETE CASCADE,
    cable_type TEXT NOT NULL DEFAULT 'cat6', -- cat6, cat6a, dac, fiber_om4, fiber_os2, power, console
    color      TEXT NOT NULL DEFAULT '#3b82f6',
    length_m   REAL NOT NULL DEFAULT 0.5,
    label      TEXT NOT NULL DEFAULT '',
    notes      TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_cables_rack ON cables(rack_id);

CREATE TABLE live_devices (
    integration_id INTEGER NOT NULL REFERENCES integrations(id) ON DELETE CASCADE,
    external_id    TEXT NOT NULL,
    name           TEXT NOT NULL DEFAULT '',
    model          TEXT NOT NULL DEFAULT '',
    kind           TEXT NOT NULL DEFAULT '',
    mac            TEXT NOT NULL DEFAULT '',
    ip             TEXT NOT NULL DEFAULT '',
    state          TEXT NOT NULL DEFAULT 'unknown', -- online, offline, adopting, degraded
    firmware       TEXT NOT NULL DEFAULT '',
    uptime_sec     INTEGER NOT NULL DEFAULT 0,
    cpu_pct        REAL NOT NULL DEFAULT 0,
    mem_pct        REAL NOT NULL DEFAULT 0,
    temp_c         REAL NOT NULL DEFAULT 0,
    poe_total_w    REAL NOT NULL DEFAULT 0,
    uplink_tx_bps  INTEGER NOT NULL DEFAULT 0,
    uplink_rx_bps  INTEGER NOT NULL DEFAULT 0,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(integration_id, external_id)
);

CREATE TABLE live_ports (
    integration_id        INTEGER NOT NULL,
    device_external_id    TEXT NOT NULL,
    port_idx              INTEGER NOT NULL,
    name                  TEXT NOT NULL DEFAULT '',
    connector             TEXT NOT NULL DEFAULT 'RJ45',
    state                 TEXT NOT NULL DEFAULT 'DOWN', -- UP, DOWN
    speed_mbps            INTEGER NOT NULL DEFAULT 0,
    max_speed_mbps        INTEGER NOT NULL DEFAULT 1000,
    poe_enabled           INTEGER NOT NULL DEFAULT 0,
    poe_active            INTEGER NOT NULL DEFAULT 0,
    poe_power_w           REAL NOT NULL DEFAULT 0,
    poe_standard          TEXT NOT NULL DEFAULT '',
    tx_bps                INTEGER NOT NULL DEFAULT 0,
    rx_bps                INTEGER NOT NULL DEFAULT 0,
    vlan                  TEXT NOT NULL DEFAULT '',
    connected_client_name TEXT NOT NULL DEFAULT '',
    connected_client_ip   TEXT NOT NULL DEFAULT '',
    connected_client_mac  TEXT NOT NULL DEFAULT '',
    updated_at            DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(integration_id, device_external_id, port_idx),
    FOREIGN KEY(integration_id, device_external_id)
        REFERENCES live_devices(integration_id, external_id) ON DELETE CASCADE
);

CREATE TABLE live_clients (
    integration_id   INTEGER NOT NULL REFERENCES integrations(id) ON DELETE CASCADE,
    client_id        TEXT NOT NULL,
    name             TEXT NOT NULL DEFAULT '',
    hostname         TEXT NOT NULL DEFAULT '',
    mac              TEXT NOT NULL DEFAULT '',
    ip               TEXT NOT NULL DEFAULT '',
    connection_type  TEXT NOT NULL DEFAULT 'wired',
    uplink_device_id TEXT NOT NULL DEFAULT '',
    uplink_port_idx  INTEGER NOT NULL DEFAULT 0,
    vlan             TEXT NOT NULL DEFAULT '',
    tx_bps           INTEGER NOT NULL DEFAULT 0,
    rx_bps           INTEGER NOT NULL DEFAULT 0,
    updated_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(integration_id, client_id)
);

CREATE TABLE live_guests (
    integration_id INTEGER NOT NULL REFERENCES integrations(id) ON DELETE CASCADE,
    node_name      TEXT NOT NULL,
    guest_type     TEXT NOT NULL, -- qemu, lxc
    vmid           INTEGER NOT NULL,
    name           TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'stopped', -- running, stopped, paused
    cpu_pct        REAL NOT NULL DEFAULT 0,
    mem_used_bytes INTEGER NOT NULL DEFAULT 0,
    mem_max_bytes  INTEGER NOT NULL DEFAULT 0,
    uptime_sec     INTEGER NOT NULL DEFAULT 0,
    ip             TEXT NOT NULL DEFAULT '',
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(integration_id, node_name, guest_type, vmid)
);

CREATE TABLE live_pools (
    integration_id INTEGER NOT NULL REFERENCES integrations(id) ON DELETE CASCADE,
    pool_name      TEXT NOT NULL,
    status         TEXT NOT NULL DEFAULT 'ONLINE',
    healthy        INTEGER NOT NULL DEFAULT 1,
    used_bytes     INTEGER NOT NULL DEFAULT 0,
    total_bytes    INTEGER NOT NULL DEFAULT 0,
    alerts_count   INTEGER NOT NULL DEFAULT 0,
    updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY(integration_id, pool_name)
);

CREATE TABLE networks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    site_id     INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    cidr        TEXT NOT NULL,
    vlan_id     INTEGER NOT NULL DEFAULT 1,
    gateway     TEXT NOT NULL DEFAULT '',
    dns         TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_networks_site ON networks(site_id);

CREATE TABLE ip_allocations (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    network_id   INTEGER NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
    ip           TEXT NOT NULL,
    hostname     TEXT NOT NULL DEFAULT '',
    mac          TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'static', -- static, dhcp, reserved, discovered
    device_id    INTEGER REFERENCES devices(id) ON DELETE SET NULL,
    notes        TEXT NOT NULL DEFAULT '',
    last_seen_at DATETIME,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(network_id, ip)
);
CREATE INDEX idx_ip_alloc_net ON ip_allocations(network_id);

CREATE TABLE probes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL,
    group_name      TEXT NOT NULL DEFAULT 'infrastructure',
    kind            TEXT NOT NULL DEFAULT 'tcp', -- icmp, tcp, http
    target          TEXT NOT NULL,
    interval_sec    INTEGER NOT NULL DEFAULT 30,
    timeout_ms      INTEGER NOT NULL DEFAULT 5000,
    expected_status INTEGER NOT NULL DEFAULT 200,
    device_id       INTEGER REFERENCES devices(id) ON DELETE SET NULL,
    enabled         INTEGER NOT NULL DEFAULT 1,
    last_status     TEXT NOT NULL DEFAULT 'unknown', -- up, down, degraded, unknown
    last_rtt_ms     REAL NOT NULL DEFAULT 0,
    last_loss_pct   REAL NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    last_checked_at DATETIME,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE probe_results (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    probe_id   INTEGER NOT NULL REFERENCES probes(id) ON DELETE CASCADE,
    status     TEXT NOT NULL,
    rtt_ms     REAL NOT NULL DEFAULT 0,
    loss_pct   REAL NOT NULL DEFAULT 0,
    error      TEXT NOT NULL DEFAULT '',
    checked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_probe_results_probe_time ON probe_results(probe_id, checked_at DESC);

CREATE TABLE alert_webhooks (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL DEFAULT 'discord', -- discord, generic
    url        TEXT NOT NULL,
    enabled    INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE alert_events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    severity     TEXT NOT NULL DEFAULT 'warning', -- info, warning, critical
    source       TEXT NOT NULL DEFAULT '',
    title        TEXT NOT NULL,
    message      TEXT NOT NULL DEFAULT '',
    acknowledged INTEGER NOT NULL DEFAULT 0,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_alert_events_created ON alert_events(created_at DESC);

CREATE TABLE dashboards (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT NOT NULL,
    slug         TEXT NOT NULL UNIQUE,
    description  TEXT NOT NULL DEFAULT '',
    is_public    INTEGER NOT NULL DEFAULT 0,
    access_token TEXT NOT NULL DEFAULT '',
    refresh_sec  INTEGER NOT NULL DEFAULT 10,
    columns      INTEGER NOT NULL DEFAULT 12,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE dashboard_widgets (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    dashboard_id INTEGER NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
    title        TEXT NOT NULL,
    kind         TEXT NOT NULL, -- rack_elevation, device_ports, probe_group, metric_tile, quick_links, ipam_summary, alerts_feed
    col_start    INTEGER NOT NULL DEFAULT 1,
    col_span     INTEGER NOT NULL DEFAULT 4,
    row_start    INTEGER NOT NULL DEFAULT 1,
    row_span     INTEGER NOT NULL DEFAULT 2,
    config_json  TEXT NOT NULL DEFAULT '{}',
    sort_order   INTEGER NOT NULL DEFAULT 0,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_widgets_dash ON dashboard_widgets(dashboard_id, sort_order);
