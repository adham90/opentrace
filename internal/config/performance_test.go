package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func clearPerformanceEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"OPENTRACE_RESOURCE_PROFILE",
		"OPENTRACE_MEMORY_MB",
		"OPENTRACE_GOMAXPROCS",
		"OPENTRACE_MEMORY_LIMIT_MB",
		"OPENTRACE_COLUMN_CACHE_MB",
		"OPENTRACE_WAL_CACHE_MB",
		"OPENTRACE_INDEX_CACHE_MB",
		"OPENTRACE_SQLITE_CACHE_MB",
		"OPENTRACE_SQLITE_MMAP_MB",
		"OPENTRACE_SEARCH_CONCURRENCY",
		"OPENTRACE_MAX_CONCURRENT_QUERIES",
		"OPENTRACE_SEAL_CHUNK_ENTRIES",
		"OPENTRACE_INGEST_RATE_LIMIT_PER_MINUTE",
		"OPENTRACE_INGEST_INFLIGHT_MB",
		"OPENTRACE_POSTPROCESS_WORKERS",
		"OPENTRACE_POSTPROCESS_QUEUE",
		"OPENTRACE_ACCESS_LOG",
		"OPENTRACE_WAL_COMPRESS_BODY",
		"OPENTRACE_WAL_SYNC",
		"OPENTRACE_LIVE_SEAL_INTERVAL",
		"OPENTRACE_LIVE_SEAL_ENTRIES",
	} {
		t.Setenv(key, "")
	}
	noContainerLimit(t)
}

// noContainerLimit points cgroup detection at a file that does not exist, so
// tests behave the same inside and outside a memory-limited container.
func noContainerLimit(t *testing.T) {
	t.Helper()
	orig := cgroupMemoryFiles
	cgroupMemoryFiles = []string{filepath.Join(t.TempDir(), "absent")}
	t.Cleanup(func() { cgroupMemoryFiles = orig })
}

func TestPerformanceConfigAutoDefaultsToSmallBudget(t *testing.T) {
	clearPerformanceEnv(t)

	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Profile != ResourceProfileAuto || cfg.MemoryMB != defaultMemoryMB || cfg.MemoryLimitMB != defaultMemoryMB {
		t.Fatalf("default budget = profile %q memory %dMB limit %dMB", cfg.Profile, cfg.MemoryMB, cfg.MemoryLimitMB)
	}
	caches := cfg.ColumnCacheMB + cfg.WALCacheMB + cfg.IndexCacheMB + cfg.SQLiteCacheMB + cfg.SQLiteMmapMB
	if caches > cfg.MemoryMB*3/4 {
		t.Fatalf("caches take %dMB of a %dMB budget", caches, cfg.MemoryMB)
	}
}

func TestPerformanceConfigMemoryMBScalesBudgets(t *testing.T) {
	clearPerformanceEnv(t)
	t.Setenv("OPENTRACE_MEMORY_MB", "1024")

	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MemoryLimitMB != 1024 || cfg.ColumnCacheMB != 128 || cfg.SealChunkEntries != 50000 || !cfg.WALCompressBody {
		t.Fatalf("1GB budget = %#v", cfg)
	}
	if cfg.SearchConcurrency != 8 || cfg.MaxConcurrentQueries != 8 || cfg.MaxScanRows != 500000 {
		t.Fatalf("1GB concurrency = %#v", cfg)
	}

	t.Setenv("OPENTRACE_MEMORY_MB", "32")
	if _, err := loadPerformanceConfig(false); err == nil {
		t.Fatal("expected an error for a budget below the minimum")
	}
}

func TestPerformanceConfigUsesContainerLimit(t *testing.T) {
	clearPerformanceEnv(t)
	limit := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(limit, []byte("1073741824\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgroupMemoryFiles = []string{limit}

	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MemoryMB != 768 {
		t.Fatalf("1GB container budget = %dMB, want 768MB", cfg.MemoryMB)
	}

	if err := os.WriteFile(limit, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MemoryMB != defaultMemoryMB {
		t.Fatalf("unlimited container budget = %dMB, want the default", cfg.MemoryMB)
	}
}

func TestPerformanceConfigTinyProfile(t *testing.T) {
	clearPerformanceEnv(t)
	t.Setenv("OPENTRACE_RESOURCE_PROFILE", "tiny")

	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GOMAXPROCS != 1 || cfg.MemoryLimitMB != 160 {
		t.Fatalf("tiny runtime budget = GOMAXPROCS %d memory %dMB", cfg.GOMAXPROCS, cfg.MemoryLimitMB)
	}
	if cfg.ColumnCacheMB != 8 || cfg.WALCacheMB != 16 || cfg.SQLiteCacheMB != 8 {
		t.Fatalf("tiny cache budget = column %dMB WAL %dMB SQLite %dMB", cfg.ColumnCacheMB, cfg.WALCacheMB, cfg.SQLiteCacheMB)
	}
	if cfg.SearchConcurrency != 1 || cfg.MaxConcurrentQueries != 2 || cfg.SealChunkEntries != 8192 {
		t.Fatalf("tiny concurrency/seal budget = %#v", cfg)
	}
	if cfg.WALCompressBody {
		t.Fatal("tiny profile should avoid transient WAL body recompression")
	}
}

func TestPerformanceConfigOverrides(t *testing.T) {
	clearPerformanceEnv(t)
	t.Setenv("OPENTRACE_RESOURCE_PROFILE", "tiny")
	t.Setenv("OPENTRACE_COLUMN_CACHE_MB", "12")
	t.Setenv("OPENTRACE_SEARCH_CONCURRENCY", "3")
	t.Setenv("OPENTRACE_ACCESS_LOG", "true")
	t.Setenv("OPENTRACE_WAL_COMPRESS_BODY", "true")

	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ColumnCacheMB != 12 || cfg.SearchConcurrency != 3 || !cfg.AccessLog || !cfg.WALCompressBody {
		t.Fatalf("overrides not applied: %#v", cfg)
	}
}

func TestPerformanceConfigRejectsInvalidValues(t *testing.T) {
	clearPerformanceEnv(t)
	t.Setenv("OPENTRACE_RESOURCE_PROFILE", "microscopic")
	if _, err := loadPerformanceConfig(false); err == nil {
		t.Fatal("expected invalid profile error")
	}

	t.Setenv("OPENTRACE_RESOURCE_PROFILE", "balanced")
	t.Setenv("OPENTRACE_SEAL_CHUNK_ENTRIES", "50001")
	if _, err := loadPerformanceConfig(false); err == nil {
		t.Fatal("expected invalid seal chunk size error")
	}
}

func TestPerformanceConfigWALSync(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
		ok   bool
	}{
		{"", 0, true},
		{"always", 0, true},
		{"ALWAYS", 0, true},
		{"1s", time.Second, true},
		{"250ms", 250 * time.Millisecond, true},
		{"0s", 0, false},
		{"-1s", 0, false},
		{"2m", 0, false},
		{"sometimes", 0, false},
	} {
		clearPerformanceEnv(t)
		t.Setenv("OPENTRACE_WAL_SYNC", tc.raw)
		cfg, err := loadPerformanceConfig(false)
		if (err == nil) != tc.ok {
			t.Fatalf("OPENTRACE_WAL_SYNC=%q: err = %v, want ok=%v", tc.raw, err, tc.ok)
		}
		if tc.ok && cfg.WALSyncInterval != tc.want {
			t.Fatalf("OPENTRACE_WAL_SYNC=%q: interval %s, want %s", tc.raw, cfg.WALSyncInterval, tc.want)
		}
	}
}

func TestPerformanceConfigLiveSeal(t *testing.T) {
	clearPerformanceEnv(t)
	cfg, err := loadPerformanceConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LiveSealInterval != 10*time.Minute || cfg.LiveSealEntries != 0 {
		t.Fatalf("live seal defaults = %s / %d", cfg.LiveSealInterval, cfg.LiveSealEntries)
	}
	t.Setenv("OPENTRACE_LIVE_SEAL_INTERVAL", "off")
	t.Setenv("OPENTRACE_LIVE_SEAL_ENTRIES", "4096")
	if cfg, err = loadPerformanceConfig(false); err != nil || cfg.LiveSealInterval != 0 || cfg.LiveSealEntries != 4096 {
		t.Fatalf("overrides not applied: %v %#v", err, cfg)
	}
	t.Setenv("OPENTRACE_LIVE_SEAL_INTERVAL", "soon")
	if _, err := loadPerformanceConfig(false); err == nil {
		t.Fatal("expected invalid live seal interval error")
	}
}
