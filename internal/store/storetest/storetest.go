// Package storetest prepares databases for the tests of other packages.
package storetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

// empty is a new database with every migration applied. Applying them takes over a second under the
// race detector, so it happens once, and every test starts from a copy.
var empty = sync.OnceValues(func() (_ []byte, err error) {
	dir, err := os.MkdirTemp("", "backplane-storetest-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "empty.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := st.Close(); err != nil { // moves everything from the WAL to the file
		return nil, err
	}
	return os.ReadFile(path)
})

// Create puts a new database at path, for store.Open to open without having to migrate it.
func Create(t testing.TB, path string) {
	t.Helper()
	db, err := empty()
	if err == nil {
		err = os.WriteFile(path, db, 0o600)
	}
	if err != nil {
		t.Fatalf("create test database: %v", err)
	}
}
