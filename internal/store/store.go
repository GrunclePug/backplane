// Package store manages SQLite persistence and domain queries for backplane.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Store holds two SQLite connection pools on the same database file:
// write (one connection) for mutations, write transactions and checkpoints,
// and read (read-only, several connections) for standalone reads, read-only
// snapshot transactions and VACUUM INTO backups. WAL lets readers run while
// the single writer commits.
type Store struct {
	write *sql.DB
	read  *sql.DB
}

// Open opens (or creates) the SQLite database file at path and applies
// pending migrations. The write pool is opened, pinged and migrated before
// the read pool is opened.
func Open(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil, fmt.Errorf("sqlite path %q must be a plain file path", path)
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create db dir %s: %w", dir, err)
		}
	}

	write, err := sql.Open("sqlite", writeDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite write pool: %w", err)
	}
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)
	if err := write.PingContext(ctx); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("ping sqlite write pool: %w", err)
	}
	_ = os.Chmod(path, 0o600)

	s := &Store{write: write}
	if err := s.migrate(ctx, path); err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}

	read, err := sql.Open("sqlite", readDSN(path))
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("open sqlite read pool: %w", err)
	}
	read.SetMaxOpenConns(4)
	read.SetMaxIdleConns(4)
	if err := read.PingContext(ctx); err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, fmt.Errorf("ping sqlite read pool: %w", err)
	}
	s.read = read
	return s, nil
}

// Close closes the read pool, then the write pool.
func (s *Store) Close() error {
	return errors.Join(s.read.Close(), s.write.Close())
}

// Ping checks database health on both pools.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.write.PingContext(ctx); err != nil {
		return err
	}
	return s.read.PingContext(ctx)
}

// fileURI turns a filesystem path into an SQLite URI path with every
// character that is special in a URI escaped.
func fileURI(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath()
}

func writeDSN(path string) string {
	return fileURI(path) + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
}

func readDSN(path string) string {
	return fileURI(path) + "?mode=ro&_pragma=busy_timeout(5000)"
}

// preUpgradeSuffix names the copy of the database made before its schema changes. An older
// Backplane can still open it.
const preUpgradeSuffix = ".before-upgrade"

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations returns the migrations in order. Two with the same version are refused: a
// database that already has one of them would never get the other.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations dir: %w", err)
	}

	var migs []migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		ver, err := strconv.Atoi(prefix)
		if err != nil {
			return nil, fmt.Errorf("parse migration version %s: %w", entry.Name(), err)
		}
		raw, err := fs.ReadFile(fsys, "migrations/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		migs = append(migs, migration{version: ver, name: entry.Name(), sql: string(raw)})
	}
	slices.SortFunc(migs, func(a, b migration) int { return a.version - b.version })
	for i, m := range migs {
		if i > 0 && migs[i-1].version == m.version {
			return nil, fmt.Errorf("migrations %s and %s have the same version", migs[i-1].name, m.name)
		}
	}
	return migs, nil
}

func (s *Store) migrate(ctx context.Context, path string) error {
	var current int
	if err := s.write.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	migs, err := loadMigrations(migrationFS)
	if err != nil {
		return err
	}
	migs = slices.DeleteFunc(migs, func(m migration) bool { return m.version <= current })

	if current > 0 && len(migs) > 0 {
		if err := vacuumInto(ctx, s.write, path+preUpgradeSuffix); err != nil {
			return fmt.Errorf("copy database before upgrade: %w", err)
		}
	}
	for _, m := range migs {
		tx, err := s.write.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		// PRAGMA user_version does not accept bound parameters in SQLite; m.version is an int.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("set user_version %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.name, err)
		}
	}
	return nil
}
