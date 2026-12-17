package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	ResourceProfileAuto     = "auto"
	ResourceProfileBalanced = "balanced"
	ResourceProfileTiny     = "tiny"

	// defaultMemoryMB is the budget when neither OPENTRACE_MEMORY_MB nor a
	// container memory limit says otherwise. It keeps a default install
	// comfortable on the smallest VMs.
	defaultMemoryMB = 256
	// minMemoryMB is the smallest budget the derived caches stay sane at.
	minMemoryMB = 64
	// containerMemoryShare is the fraction of a detected container limit
	// OpenTrace budgets for itself, leaving headroom for the runtime and
	// the page cache before the kernel OOM-kills the process.
	containerMemoryShare = 0.75
	// largeMemoryMB is the budget from which full-size seal chunks and WAL
	// body compression are worth their memory and CPU.
	largeMemoryMB = 512
)

// cgroupMemoryFiles are where cgroup v2 and v1 publish a container's memory
// limit.
var cgroupMemoryFiles = []string{
	"/sys/fs/cgroup/memory.max",
	"/sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// PerformanceConfig is one coherent memory/concurrency budget. Keeping these
// values together prevents independent caches from each assuming they own most
// of a small VM.
type PerformanceConfig struct {
	Profile string
	// MemoryMB is the budget the auto profile derived everything from; zero
	// for the fixed presets.
	MemoryMB             int
	GOMAXPROCS           int
	MemoryLimitMB        int
	ColumnCacheMB        int
	WALCacheMB           int
	IndexCacheMB         int
	SQLiteCacheMB        int
	SQLiteMmapMB         int
	SearchConcurrency    int
	MaxConcurrentQueries int
	SealChunkEntries     int
	MaxScanRows          int
	IngestRatePerMinute  int
	IngestInFlightMB     int
	PostprocessWorkers   int
	PostprocessQueue     int
	AccessLog            bool
	WALCompressBody      bool
	// WALSyncInterval is OPENTRACE_WAL_SYNC: zero fsyncs the WAL on every
	// ingest request ("always"); a duration fsyncs at most once per interval.
	WALSyncInterval time.Duration
	// LiveSealInterval is how often the unsealed hour is written out as
	// indexed chunks (zero disables); LiveSealEntries seals sooner once that
	// many rows are waiting (zero derives it from SealChunkEntries).
	LiveSealInterval time.Duration
	LiveSealEntries  int
}

const (
	// defaultLiveSealInterval bounds how long a row waits in the WAL before
	// it is indexed like sealed data.
	defaultLiveSealInterval = 10 * time.Minute
	// maxWALSyncInterval bounds the data a power failure can take in
	// interval mode.
	maxWALSyncInterval = time.Minute
	// walSyncAlways is the OPENTRACE_WAL_SYNC value for per-request fsync.
	walSyncAlways = "always"
)

func balancedPerformanceConfig(devMode bool) PerformanceConfig {
	return PerformanceConfig{
		Profile:              ResourceProfileBalanced,
		ColumnCacheMB:        64,
		WALCacheMB:           64,
		IndexCacheMB:         16,
		SQLiteCacheMB:        64,
		SQLiteMmapMB:         30,
		SearchConcurrency:    8,
		MaxConcurrentQueries: 8,
		SealChunkEntries:     50000,
		MaxScanRows:          500000,
		IngestRatePerMinute:  600000,
		IngestInFlightMB:     64,
		PostprocessWorkers:   2,
		PostprocessQueue:     128,
		AccessLog:            devMode,
		WALCompressBody:      true,
		LiveSealInterval:     defaultLiveSealInterval,
	}
}

// EffectivePerformance supplies balanced defaults for Config literals created
// by tests and embedders that predate the nested performance settings.
func (c *Config) EffectivePerformance() PerformanceConfig {
	if c == nil {
		return balancedPerformanceConfig(false)
	}
	if c.Performance.Profile == "" {
		return balancedPerformanceConfig(c.DevMode)
	}
	return c.Performance
}

func tinyPerformanceConfig(devMode bool) PerformanceConfig {
	return PerformanceConfig{
		Profile:              ResourceProfileTiny,
		GOMAXPROCS:           1,
		MemoryLimitMB:        160,
		ColumnCacheMB:        8,
		WALCacheMB:           16,
		IndexCacheMB:         8,
		SQLiteCacheMB:        8,
		SQLiteMmapMB:         4,
		SearchConcurrency:    1,
		MaxConcurrentQueries: 2,
		SealChunkEntries:     8192,
		MaxScanRows:          50000,
		IngestRatePerMinute:  600000,
		IngestInFlightMB:     16,
		PostprocessWorkers:   1,
		PostprocessQueue:     32,
		AccessLog:            devMode,
		// The WAL is transient and its sealed body column is compressed later.
		// Skipping the first compression trades disk bandwidth for much less CPU.
		WALCompressBody:  false,
		LiveSealInterval: defaultLiveSealInterval,
	}
}

// memoryPerformanceConfig derives every budget from one memory figure, so a
// single OPENTRACE_MEMORY_MB is enough to size the process. The Go memory limit
// is set to the whole budget; the caches together take about half of it, and
// the rest is working memory for ingest, queries and the seal.
func memoryPerformanceConfig(memoryMB int, devMode bool) PerformanceConfig {
	memoryMB = max(memoryMB, minMemoryMB)
	large := memoryMB >= largeMemoryMB
	sealChunk := 8192
	if large {
		sealChunk = 50000
	}
	return PerformanceConfig{
		Profile:              ResourceProfileAuto,
		MemoryMB:             memoryMB,
		MemoryLimitMB:        memoryMB,
		ColumnCacheMB:        memoryMB / 8,
		WALCacheMB:           memoryMB / 8,
		IndexCacheMB:         memoryMB / 16,
		SQLiteCacheMB:        memoryMB / 16,
		SQLiteMmapMB:         min(memoryMB/16, 64),
		SearchConcurrency:    clamp(memoryMB/128, 1, 8),
		MaxConcurrentQueries: clamp(memoryMB/64, 2, 8),
		SealChunkEntries:     sealChunk,
		MaxScanRows:          clamp(memoryMB*1000, 50000, 500000),
		IngestRatePerMinute:  600000,
		IngestInFlightMB:     clamp(memoryMB/8, 10, 64),
		PostprocessWorkers:   clamp(memoryMB/256, 1, 2),
		PostprocessQueue:     clamp(memoryMB/4, 32, 128),
		AccessLog:            devMode,
		WALCompressBody:      large,
		LiveSealInterval:     defaultLiveSealInterval,
	}
}

func clamp(v, lo, hi int) int {
	return min(max(v, lo), hi)
}

// autoMemoryMB picks the budget: OPENTRACE_MEMORY_MB, else a share of the
// container's memory limit, else defaultMemoryMB.
func autoMemoryMB() (int, error) {
	if raw := os.Getenv("OPENTRACE_MEMORY_MB"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < minMemoryMB || v > 1<<20 {
			return 0, fmt.Errorf("invalid value for OPENTRACE_MEMORY_MB: %q (want an integer from %d to %d)", raw, minMemoryMB, 1<<20)
		}
		return v, nil
	}
	if limit := containerMemoryMB(); limit > 0 {
		return max(int(float64(limit)*containerMemoryShare), minMemoryMB), nil
	}
	return defaultMemoryMB, nil
}

// containerMemoryMB returns the cgroup memory limit in MB, or 0 when there is
// none (bare metal, a VM, or an unlimited container).
func containerMemoryMB() int {
	for _, path := range cgroupMemoryFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		bytes, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || bytes <= 0 || bytes >= 1<<50 {
			return 0
		}
		return int(bytes >> 20)
	}
	return 0
}

func loadPerformanceConfig(devMode bool) (PerformanceConfig, error) {
	profile := strings.ToLower(envOrDefault("OPENTRACE_RESOURCE_PROFILE", ResourceProfileAuto))
	var cfg PerformanceConfig
	switch profile {
	case ResourceProfileAuto:
		memoryMB, err := autoMemoryMB()
		if err != nil {
			return PerformanceConfig{}, err
		}
		cfg = memoryPerformanceConfig(memoryMB, devMode)
	case ResourceProfileBalanced:
		cfg = balancedPerformanceConfig(devMode)
	case ResourceProfileTiny:
		cfg = tinyPerformanceConfig(devMode)
	default:
		return PerformanceConfig{}, fmt.Errorf("invalid value for OPENTRACE_RESOURCE_PROFILE: %q (want auto, balanced or tiny)", profile)
	}

	intOverrides := []struct {
		key string
		dst *int
		min int
		max int
	}{
		{"OPENTRACE_GOMAXPROCS", &cfg.GOMAXPROCS, 0, 1024},
		{"OPENTRACE_MEMORY_LIMIT_MB", &cfg.MemoryLimitMB, 0, 1 << 20},
		{"OPENTRACE_COLUMN_CACHE_MB", &cfg.ColumnCacheMB, 0, 1 << 20},
		{"OPENTRACE_WAL_CACHE_MB", &cfg.WALCacheMB, 0, 1 << 20},
		{"OPENTRACE_INDEX_CACHE_MB", &cfg.IndexCacheMB, 0, 1 << 20},
		{"OPENTRACE_SQLITE_CACHE_MB", &cfg.SQLiteCacheMB, 0, 1 << 20},
		{"OPENTRACE_SQLITE_MMAP_MB", &cfg.SQLiteMmapMB, 0, 1 << 20},
		{"OPENTRACE_SEARCH_CONCURRENCY", &cfg.SearchConcurrency, 1, 1024},
		{"OPENTRACE_MAX_CONCURRENT_QUERIES", &cfg.MaxConcurrentQueries, 1, 1024},
		{"OPENTRACE_SEAL_CHUNK_ENTRIES", &cfg.SealChunkEntries, 512, 50000},
		{"OPENTRACE_MAX_SCAN_ROWS", &cfg.MaxScanRows, 1000, 10000000},
		{"OPENTRACE_LIVE_SEAL_ENTRIES", &cfg.LiveSealEntries, 512, 50000},
		{"OPENTRACE_INGEST_RATE_LIMIT_PER_MINUTE", &cfg.IngestRatePerMinute, 1, 1 << 30},
		{"OPENTRACE_INGEST_INFLIGHT_MB", &cfg.IngestInFlightMB, 10, 1 << 20},
		{"OPENTRACE_POSTPROCESS_WORKERS", &cfg.PostprocessWorkers, 1, 1024},
		{"OPENTRACE_POSTPROCESS_QUEUE", &cfg.PostprocessQueue, 1, 1 << 20},
	}
	for _, override := range intOverrides {
		if err := envIntOverride(override.key, override.dst, override.min, override.max); err != nil {
			return PerformanceConfig{}, err
		}
	}
	if err := envBoolOverride("OPENTRACE_ACCESS_LOG", &cfg.AccessLog); err != nil {
		return PerformanceConfig{}, err
	}
	if err := envBoolOverride("OPENTRACE_WAL_COMPRESS_BODY", &cfg.WALCompressBody); err != nil {
		return PerformanceConfig{}, err
	}
	if err := parseWALSync(os.Getenv("OPENTRACE_WAL_SYNC"), &cfg.WALSyncInterval); err != nil {
		return PerformanceConfig{}, err
	}
	if err := envDurationOverride("OPENTRACE_LIVE_SEAL_INTERVAL", &cfg.LiveSealInterval, 0, 24*time.Hour); err != nil {
		return PerformanceConfig{}, err
	}
	return cfg, nil
}

// parseWALSync reads OPENTRACE_WAL_SYNC: empty or "always" fsyncs every
// ingest request; a positive duration up to maxWALSyncInterval fsyncs at most
// once per interval.
func parseWALSync(raw string, dst *time.Duration) error {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == walSyncAlways {
		*dst = 0
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > maxWALSyncInterval {
		return fmt.Errorf("invalid value for OPENTRACE_WAL_SYNC: %q (want %q or a duration from 1ms to %s, e.g. 1s)", raw, walSyncAlways, maxWALSyncInterval)
	}
	*dst = d
	return nil
}

// envDurationOverride reads a duration; "0" or "off" set it to zero.
func envDurationOverride(key string, dst *time.Duration, minValue, maxValue time.Duration) error {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if raw == "" {
		return nil
	}
	if raw == "off" || raw == "0" {
		*dst = 0
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < minValue || d > maxValue {
		return fmt.Errorf("invalid value for %s: %q (want a duration up to %s, or off)", key, raw, maxValue)
	}
	*dst = d
	return nil
}

func envIntOverride(key string, dst *int, minValue, maxValue int) error {
	raw := os.Getenv(key)
	if raw == "" {
		return nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minValue || value > maxValue {
		return fmt.Errorf("invalid value for %s: %q (want an integer from %d to %d)", key, raw, minValue, maxValue)
	}
	*dst = value
	return nil
}

func envBoolOverride(key string, dst *bool) error {
	raw := os.Getenv(key)
	if raw == "" {
		return nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return fmt.Errorf("invalid value for %s: %q (want true or false)", key, raw)
	}
	*dst = value
	return nil
}
