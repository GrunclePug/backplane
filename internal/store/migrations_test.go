package store

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadMigrations(t *testing.T) {
	files := func(names ...string) fstest.MapFS {
		fsys := fstest.MapFS{"migrations/notes.txt": {}}
		for _, n := range names {
			fsys["migrations/"+n] = &fstest.MapFile{Data: []byte("SELECT 1;")}
		}
		return fsys
	}
	migs, err := loadMigrations(files("010_ten.sql", "2_two.sql", "001_one.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(migs) != 3 || migs[0].version != 1 || migs[1].version != 2 || migs[2].version != 10 {
		t.Errorf("got %+v, want versions 1, 2 and 10", migs)
	}
	if _, err := loadMigrations(files("001_one.sql", "017_a.sql", "017_b.sql")); err == nil || !strings.Contains(err.Error(), "017_a.sql and 017_b.sql have the same version") {
		t.Errorf("two migrations with version 17: %v", err)
	}
	if _, err := loadMigrations(migrationFS); err != nil {
		t.Error(err)
	}
}
