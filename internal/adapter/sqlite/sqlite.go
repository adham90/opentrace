package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/adham90/opentrace/migrations"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	_ "modernc.org/sqlite"
)

// SQLite tuning constants — extracted from pragmas and DSN parameters.
const (
	sqliteBusyTimeoutMs = 5000     // milliseconds to wait for a locked table
	sqliteCacheSizeKB   = -64000   // negative = KB; 64 MB page cache (default ~2 MB)
	sqliteMmapSize      = 30000000 // 30 MB memory-mapped I/O window
)

// SQLiteOptions controls the per-process SQLite memory budget. SQLite's page
// cache and mmap window live alongside the Go heap, so they must be part of the
// same resource profile rather than fixed, independent reservations.
type SQLiteOptions struct {
	CacheSizeKB int
	MmapSize    int64
}

// DefaultSQLiteOptions preserves the balanced profile for existing callers.
func DefaultSQLiteOptions() SQLiteOptions {
	return SQLiteOptions{CacheSizeKB: sqliteCacheSizeKB, MmapSize: sqliteMmapSize}
}

// OpenSQLite opens a SQLite database with recommended settings.
// Returns a *bun.DB wrapping the underlying *sql.DB. Use db.DB to access the raw *sql.DB.
func OpenSQLite(path string) (*bun.DB, error) {
	return OpenSQLiteWithOptions(path, DefaultSQLiteOptions())
}

// OpenSQLiteWithOptions opens SQLite with an explicit page-cache and mmap
// budget. A zero cache size asks SQLite to use its own small default; a zero
// mmap size disables mmap.
func OpenSQLiteWithOptions(path string, opts SQLiteOptions) (*bun.DB, error) {
	// modernc.org/sqlite ignores mattn-style params (_journal_mode/_busy_timeout);
	// it honors _pragma=NAME(VALUE), applied on every connection open. WAL + a real
	// busy_timeout are required for the file-WAL durability model and for
	// synchronous=NORMAL below to be crash-safe.
	dsn := fmt.Sprintf("%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(%d)&_pragma=foreign_keys(on)", path, sqliteBusyTimeoutMs)
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}
	sqldb.SetMaxOpenConns(1) // SQLite handles one writer at a time

	db := bun.NewDB(sqldb, sqlitedialect.New())

	// Performance PRAGMAs — safe with WAL mode
	if err := applySQLitePragmasWithOptions(db.DB, opts); err != nil {
		db.Close()
		return nil, fmt.Errorf("applying pragmas: %w", err)
	}

	return db, nil
}

// maxReadOnlyConns bounds a read-only handle's connections. Readers do not
// serialize on SQLite's single writer, so a few may run at once.
const maxReadOnlyConns = 4

// OpenSQLiteReadOnly opens an existing database for queries only, for a
// process that shares the data directory with the server that owns it (a
// local ` + "`opentrace mcp`" + `). It creates no file, runs no migration and rejects
// every write with SQLITE_READONLY.
//
// While the owner runs, its -wal and -shm files exist and a mode=ro
// connection reads through them, seeing the owner's commits. With no -wal
// file the database is fully checkpointed and nobody is writing it; mode=ro
// would then create -wal and -shm files of its own, so it is opened
// immutable instead, which takes no locks and touches nothing. An owner that
// starts while such a handle is open is not seen by it.
func OpenSQLiteReadOnly(path string, opts SQLiteOptions) (*bun.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("opening sqlite read-only: %w", err)
	}
	query := url.Values{}
	query.Set("mode", "ro")
	if _, err := os.Stat(path + "-wal"); errors.Is(err, fs.ErrNotExist) {
		query.Set("immutable", "1")
	}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", sqliteBusyTimeoutMs))
	query.Add("_pragma", "query_only(1)")
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: query.Encode()}).String()
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite read-only: %w", err)
	}
	sqldb.SetMaxOpenConns(maxReadOnlyConns)

	db := bun.NewDB(sqldb, sqlitedialect.New())
	if err := applyReadOnlyPragmas(db.DB, opts); err != nil {
		db.Close()
		return nil, fmt.Errorf("applying pragmas: %w", err)
	}
	return db, nil
}

// applyReadOnlyPragmas sets the memory budget on a read-only handle. The
// journal and durability pragmas are the owner's to set.
func applyReadOnlyPragmas(db *sql.DB, opts SQLiteOptions) error {
	cacheSize := opts.CacheSizeKB
	if cacheSize > 0 {
		cacheSize = -cacheSize
	}
	pragmas := []string{
		fmt.Sprintf("PRAGMA cache_size = %d", cacheSize),
		fmt.Sprintf("PRAGMA mmap_size = %d", max(opts.MmapSize, 0)),
		"PRAGMA temp_store = MEMORY",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("executing %q: %w", p, err)
		}
	}
	return nil
}

// SQLiteSchemaVersion reports the migration version a database is at and the
// latest one this build ships, without changing anything.
func SQLiteSchemaVersion(db *bun.DB) (current, latest int, err error) {
	if err := db.DB.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&current); err != nil {
		return 0, 0, fmt.Errorf("reading schema version: %w", err)
	}
	upFiles, err := migrationFiles()
	if err != nil {
		return 0, 0, err
	}
	for _, name := range upFiles {
		var version int
		if _, err := fmt.Sscanf(name, "%06d_", &version); err == nil {
			latest = max(latest, version)
		}
	}
	return current, latest, nil
}

// migrationFiles lists the embedded .up.sql migrations in order.
func migrationFiles() ([]string, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("reading migrations: %w", err)
	}
	var upFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			upFiles = append(upFiles, e.Name())
		}
	}
	sort.Strings(upFiles)
	return upFiles, nil
}

// applySQLitePragmas sets performance-critical PRAGMAs on the database.
// These are safe to use with WAL journal mode.
func applySQLitePragmas(db *sql.DB) error {
	return applySQLitePragmasWithOptions(db, DefaultSQLiteOptions())
}

func applySQLitePragmasWithOptions(db *sql.DB, opts SQLiteOptions) error {
	cacheSize := opts.CacheSizeKB
	if cacheSize > 0 {
		// Positive cache_size is pages; callers express a byte budget in KiB.
		cacheSize = -cacheSize
	}
	if opts.MmapSize < 0 {
		opts.MmapSize = 0
	}
	pragmas := []string{
		"PRAGMA journal_mode = WAL",                                  // required; DSN _pragma also sets this, kept here as the visible source of truth
		fmt.Sprintf("PRAGMA busy_timeout = %d", sqliteBusyTimeoutMs), // wait on a locked DB instead of failing immediately
		"PRAGMA foreign_keys = ON",                                   // enforce FK constraints (mattn DSN param not supported by modernc driver)
		fmt.Sprintf("PRAGMA cache_size = %d", cacheSize),             // negative value is a KiB budget
		"PRAGMA synchronous = NORMAL",                                // safe with WAL, skips fsync per write
		fmt.Sprintf("PRAGMA mmap_size = %d", opts.MmapSize),          // explicit process memory budget
		"PRAGMA temp_store = MEMORY",                                 // temp tables in RAM
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return fmt.Errorf("executing %q: %w", p, err)
		}
	}
	return nil
}

// RunSQLiteMigrations applies all pending SQLite migrations using a simple
// schema_version tracking table.
func RunSQLiteMigrations(db *bun.DB) error {
	sqldb := db.DB // underlying *sql.DB for migration execution

	// Create version tracking table
	if _, err := sqldb.Exec(`CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL DEFAULT (datetime('now'))
	)`); err != nil {
		return fmt.Errorf("creating schema_version table: %w", err)
	}

	// Get current version
	var currentVersion int
	err := sqldb.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("reading schema version: %w", err)
	}

	upFiles, err := migrationFiles()
	if err != nil {
		return err
	}

	// Apply migrations
	for _, name := range upFiles {
		// Extract version number from filename (e.g., "000001_init.up.sql" -> 1)
		var version int
		if _, err := fmt.Sscanf(name, "%06d_", &version); err != nil {
			continue
		}

		if version <= currentVersion {
			continue
		}

		content, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("reading migration %s: %w", name, err)
		}

		start := time.Now()
		if err := applyMigration(sqldb, name, string(content), version); err != nil {
			return err
		}
		slog.Info("migration applied", "name", name, "version", version, "elapsed_ms", time.Since(start).Milliseconds())
	}

	return nil
}

// applyMigration runs a single migration in a transaction. If the migration
// contains "-- pragma:foreign_keys_off", foreign key checks are disabled on a
// dedicated connection for the duration (required for table-recreation migrations
// since PRAGMA foreign_keys cannot be changed inside a transaction).
func applyMigration(db *sql.DB, name, content string, version int) error {
	needsFKOff := strings.Contains(content, "-- pragma:foreign_keys_off")

	if needsFKOff {
		conn, err := db.Conn(context.Background())
		if err != nil {
			return fmt.Errorf("getting conn for migration %s: %w", name, err)
		}
		defer conn.Close()

		if _, err := conn.ExecContext(context.Background(), "PRAGMA foreign_keys=OFF"); err != nil {
			return fmt.Errorf("disabling FK for migration %s: %w", name, err)
		}
		defer conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")

		tx, err := conn.BeginTx(context.Background(), nil)
		if err != nil {
			return fmt.Errorf("begin tx for migration %s: %w", name, err)
		}

		if _, err := tx.Exec(content); err != nil {
			tx.Rollback()
			return fmt.Errorf("executing migration %s: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (?)`, version); err != nil {
			tx.Rollback()
			return fmt.Errorf("recording migration %s: %w", name, err)
		}
		return tx.Commit()
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx for migration %s: %w", name, err)
	}

	if _, err := tx.Exec(content); err != nil {
		tx.Rollback()
		return fmt.Errorf("executing migration %s: %w", name, err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (?)`, version); err != nil {
		tx.Rollback()
		return fmt.Errorf("recording migration %s: %w", name, err)
	}
	return tx.Commit()
}
