package main

import (
	"context"
	"os"
	"testing"

	dbstore "github.com/adham90/opentrace/internal/adapter/sqlite"
)

// TestSeedOnFreshDatabase guards the first command a new self-hoster runs. It
// is also the demo path: a schema drift between a migration and any store the
// seed writes through shows up here rather than in front of someone.
func TestSeedOnFreshDatabase(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OPENTRACE_DATA_DIR", dir)
	// Keep the seed off any .env in the working tree.
	t.Setenv("OPENTRACE_PORT", "0")

	if err := runSeed(); err != nil {
		t.Fatalf("seed on a fresh data dir: %v", err)
	}

	// Seeding twice must stay clean — it is documented as idempotent.
	if err := runSeed(); err != nil {
		t.Fatalf("second seed: %v", err)
	}

	db, err := dbstore.OpenSQLite(dir + "/opentrace.db")
	if err != nil {
		t.Fatalf("opening seeded database: %v", err)
	}
	defer db.Close()

	for table, want := range map[string]int{"servers": 5, "watches": 6} {
		var n int
		if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("counting %s: %v", table, err)
		}
		if n != want {
			t.Errorf("%s has %d rows after two seeds, want %d", table, n, want)
		}
	}

	if _, err := os.Stat(dir + "/logs"); err != nil {
		t.Errorf("no log segments written: %v", err)
	}
}
