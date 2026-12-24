package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenSplitsReadAndWritePools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Characters that are special in a URI must be escaped in the DSN.
	dir := filepath.Join(t.TempDir(), "a dir#with?odd&chars%")
	st, err := Open(ctx, filepath.Join(dir, "bp.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if got := st.write.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("write MaxOpenConnections = %d, want 1", got)
	}
	if got := st.read.Stats().MaxOpenConnections; got != 4 {
		t.Errorf("read MaxOpenConnections = %d, want 4", got)
	}

	var mode string
	if err := st.write.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	var fk int
	if err := st.write.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("write foreign_keys = %d, %v; want 1", fk, err)
	}

	if _, err := st.write.ExecContext(ctx, `INSERT INTO sites (name, slug) VALUES ('Pool', 'pool')`); err != nil {
		t.Fatalf("write insert: %v", err)
	}
	var n int
	if err := st.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM sites WHERE slug = 'pool'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("read after write = %d, %v; want 1", n, err)
	}
	if _, err := st.read.ExecContext(ctx, `INSERT INTO sites (name, slug) VALUES ('Nope', 'nope')`); err == nil {
		t.Fatal("read pool accepted a write; want a read-only error")
	}
}

func TestOpenRejectsNonFilePaths(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"", ":memory:", "file::memory:?cache=shared", "file:x.db"} {
		if st, err := Open(context.Background(), p); err == nil {
			_ = st.Close()
			t.Errorf("Open(%q) succeeded, want error", p)
		}
	}
}
