package engine

import (
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/ingest"
)

// Default resource budgets. They are what a Store uses when the caller starts
// from DefaultOptions and changes nothing — the balanced profile's figures.
const (
	defaultWALCacheBytes        int64 = 64 << 20
	defaultWALCacheMaxEntries         = 200_000
	defaultIndexCacheBytes      int64 = 16 << 20
	defaultSearchConcurrency          = 8
	defaultMaxConcurrentQueries       = 8
	defaultMaxScanRows                = 500000
)

// Options configures a Store. Every budget that used to be a package-level
// variable lives here, so two stores in one process (tests, the CLI next to a
// server) can no longer reconfigure each other, and nothing has to be set
// "before the store is opened".
//
// Start from DefaultOptions and override fields: NewStore takes each field as
// given, so a zero cache budget means "disabled", not "default".
type Options struct {
	// SamplingRules and PII configure the ingest pipeline.
	SamplingRules []ingest.SamplingRule
	PII           ingest.PIIConfig

	// ColumnCacheBytes bounds decoded sealed-chunk columns kept across queries.
	// Zero disables the cache.
	ColumnCacheBytes int64
	// WALCacheBytes and WALCacheMaxEntries bound the parsed live WAL kept
	// between queries. Entry count is not a memory budget, so both apply.
	// Either at zero disables the cache; queries then stream the WAL.
	WALCacheBytes      int64
	WALCacheMaxEntries int
	// IndexCacheBytes bounds parsed inverted indexes kept across queries.
	IndexCacheBytes int64

	// SearchConcurrency bounds how many sealed segments one query scans in
	// parallel. Values below one are treated as one.
	SearchConcurrency int
	// MaxConcurrentQueries bounds whole-query working sets across requests.
	// Zero leaves them unbounded.
	MaxConcurrentQueries int
	// MaxScanRows caps how many rows an aggregate scan may hold at once.
	MaxScanRows int

	// SealChunkEntries is the physical row-group size for newly sealed
	// segments. Out-of-range values fall back to the logical chunk size.
	SealChunkEntries int
	// CompressWALBodies stores bodies zstd-compressed in the WAL. Both
	// representations are self-describing and readable either way.
	CompressWALBodies bool

	// WALSyncInterval selects the WAL's durability mode. Zero fsyncs before
	// every ingest request returns (group commit shares one fsync across
	// concurrent requests). A positive interval returns once the bytes are
	// written and fsyncs from a background flusher at most once per interval:
	// a power failure or kernel crash can lose up to that much acknowledged
	// data (a process crash cannot — the bytes are already in the page cache).
	// Rotation, seal and shutdown always fsync.
	WALSyncInterval time.Duration

	// LiveSealInterval enables progressive sealing of the unsealed hour (see
	// liveseal.go): its rows are written out as indexed chunks at least this
	// often, so queries over recent data stop scanning the WAL row by row.
	// Zero disables it; the hour is then indexed only by the hourly seal.
	// DefaultOptions leaves it off so an embedded store starts no background
	// work unasked; the server turns it on (OPENTRACE_LIVE_SEAL_INTERVAL).
	LiveSealInterval time.Duration
	// LiveSealEntries seals early once this many rows are waiting. Zero means
	// min(SealChunkEntries, 16384).
	LiveSealEntries int

	// Reader marks a store opened by a process that shares the data dir with
	// the server that owns it, such as a local `opentrace mcp`. It starts no
	// live sealer and leaves the open hour's chunk files alone: both belong to
	// the owner, and touching them would race its sealing.
	Reader bool

	// blockRows is the column block size of sealed chunks; zero means
	// chunk.DefaultBlockRows. Tests shrink it to get many blocks per chunk.
	blockRows int
}

// DefaultOptions returns the configuration a Store uses out of the box.
func DefaultOptions() Options {
	return Options{
		ColumnCacheBytes:     defaultColumnCacheBytes,
		WALCacheBytes:        defaultWALCacheBytes,
		WALCacheMaxEntries:   defaultWALCacheMaxEntries,
		IndexCacheBytes:      defaultIndexCacheBytes,
		SearchConcurrency:    defaultSearchConcurrency,
		MaxConcurrentQueries: defaultMaxConcurrentQueries,
		MaxScanRows:          defaultMaxScanRows,
		SealChunkEntries:     chunkSize,
		CompressWALBodies:    true,
	}
}

// normalized clamps values that cannot be honoured literally.
func (o Options) normalized() Options {
	if o.SearchConcurrency < 1 {
		o.SearchConcurrency = 1
	}
	if o.MaxConcurrentQueries < 0 {
		o.MaxConcurrentQueries = 0
	}
	if o.MaxScanRows < 1 {
		o.MaxScanRows = defaultMaxScanRows
	}
	o.SealChunkEntries = effectiveSealChunkEntries(o.SealChunkEntries)
	if o.blockRows <= 0 {
		o.blockRows = chunk.DefaultBlockRows
	}
	if o.LiveSealEntries <= 0 {
		o.LiveSealEntries = min(o.SealChunkEntries, defaultLiveSealEntries)
	}
	if o.LiveSealInterval < 0 {
		o.LiveSealInterval = 0
	}
	if o.WALSyncInterval < 0 {
		o.WALSyncInterval = 0
	}
	return o
}
