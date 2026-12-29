-- The Proxmox VE virtual machine or container that a machine is. Its number is unique in a cluster
-- and stays the same on another node, so the node and its rack come from live data. A machine that
-- is one has no rack device of its own.
ALTER TABLE managed_hosts ADD COLUMN guest_vmid INTEGER;
ALTER TABLE managed_hosts ADD COLUMN guest_integration_id INTEGER REFERENCES integrations(id) ON DELETE SET NULL
    CHECK (guest_integration_id IS NULL OR device_id IS NULL);
CREATE UNIQUE INDEX idx_managed_hosts_guest ON managed_hosts(guest_integration_id, guest_vmid);
