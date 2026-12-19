package sqlite

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
)

type dbFileState struct {
	size int64
	mod  time.Time
}

func snapshotFiles(t *testing.T, dir string) map[string]dbFileState {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]dbFileState{}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = dbFileState{size: fi.Size(), mod: fi.ModTime()}
	}
	return out
}

// ownerDB creates a migrated database the way `opentrace serve` does, in a
// directory whose name needs escaping in a URI.
func ownerDB(t *testing.T) (*bun.DB, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data dir #1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "opentrace.db")
	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RunSQLiteMigrations(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO app_config (key, value) VALUES ('ro_probe', 'one')"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func readProbe(t *testing.T, db *bun.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow("SELECT value FROM app_config WHERE key = 'ro_probe'").Scan(&v); err != nil {
		t.Fatalf("read probe: %v", err)
	}
	return v
}

func assertReadOnlyHandle(t *testing.T, ro *bun.DB) {
	t.Helper()
	current, latest, err := SQLiteSchemaVersion(ro)
	if err != nil {
		t.Fatalf("SQLiteSchemaVersion: %v", err)
	}
	if current != latest || latest == 0 {
		t.Fatalf("schema version %d, latest %d", current, latest)
	}
	_, err = ro.Exec("INSERT INTO app_config (key, value) VALUES ('ro_write', 'x')")
	if err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("write through a read-only handle: %v", err)
	}
}

// TestOpenSQLiteReadOnly_BesideARunningOwner: with the owner's handle open, a
// read-only handle sees its commits, cannot write, and creates no file.
func TestOpenSQLiteReadOnly_BesideARunningOwner(t *testing.T) {
	owner, path := ownerDB(t)
	defer owner.Close()
	before := snapshotFiles(t, filepath.Dir(path))

	ro, err := OpenSQLiteReadOnly(path, DefaultSQLiteOptions())
	if err != nil {
		t.Fatalf("OpenSQLiteReadOnly: %v", err)
	}
	if got := readProbe(t, ro); got != "one" {
		t.Fatalf("probe %q, want one", got)
	}
	assertReadOnlyHandle(t, ro)
	if _, err := owner.Exec("UPDATE app_config SET value = 'two' WHERE key = 'ro_probe'"); err != nil {
		t.Fatal(err)
	}
	if got := readProbe(t, ro); got != "two" {
		t.Fatalf("probe %q after the owner's update, want two", got)
	}
	ro.Close()

	after := snapshotFiles(t, filepath.Dir(path))
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Fatalf("the read-only handle created %s", name)
		}
	}
}

// TestOpenSQLiteReadOnly_OwnerStopped: with no owner running (no -wal file),
// a read-only handle still reads and leaves the directory byte-for-byte
// alone; a mode=ro open there would create -wal and -shm files.
func TestOpenSQLiteReadOnly_OwnerStopped(t *testing.T) {
	owner, path := ownerDB(t)
	owner.Close()
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Skipf("closing the owner left a -wal file: %v", err)
	}
	before := snapshotFiles(t, filepath.Dir(path))

	ro, err := OpenSQLiteReadOnly(path, DefaultSQLiteOptions())
	if err != nil {
		t.Fatalf("OpenSQLiteReadOnly: %v", err)
	}
	if got := readProbe(t, ro); got != "one" {
		t.Fatalf("probe %q, want one", got)
	}
	assertReadOnlyHandle(t, ro)
	ro.Close()

	if after := snapshotFiles(t, filepath.Dir(path)); !reflect.DeepEqual(after, before) {
		t.Fatalf("the read-only handle changed the directory:\nbefore %v\nafter  %v", before, after)
	}
}

// TestOpenSQLiteReadOnly_Missing: a missing database is an error, not a new
// empty file.
func TestOpenSQLiteReadOnly_Missing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opentrace.db")
	if _, err := OpenSQLiteReadOnly(path, DefaultSQLiteOptions()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenSQLiteReadOnly on a missing file: %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the open created %s", path)
	}
}
