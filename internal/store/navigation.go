package store

import (
	"context"
	"fmt"
)

// PagesInUse says which of the pages that can be empty have something on them. Clients counts as
// in use when an integration that reports them is on, so that the page doesn't come and go with a
// failed poll.
func (s *Store) PagesInUse(ctx context.Context) (map[string]bool, error) {
	var clients, dashboards, networks, monitors bool
	err := s.read.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM integrations WHERE enabled = 1 AND kind IN ('unifi', 'demo')),
		EXISTS (SELECT 1 FROM dashboards),
		EXISTS (SELECT 1 FROM networks),
		EXISTS (SELECT 1 FROM probes) OR EXISTS (SELECT 1 FROM alert_webhooks)`,
	).Scan(&clients, &dashboards, &networks, &monitors)
	if err != nil {
		return nil, fmt.Errorf("find pages in use: %w", err)
	}
	return map[string]bool{"clients": clients, "dashboards": dashboards, "ipam": networks, "probes": monitors}, nil
}
