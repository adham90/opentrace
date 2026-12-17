package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/wal"
)

// The search latency report builds a realistic multi-day store and times the
// queries agents actually run against it. It is opt-in (OPENTRACE_SEARCH_BENCH=1)
// because the population is millions of rows; the knobs below size it.
//
//	OPENTRACE_SEARCH_BENCH=1            enable
//	OPENTRACE_SEARCH_BENCH_HOURS=24     dense sealed hours
//	OPENTRACE_SEARCH_BENCH_ROWS=120000  rows per dense hour (and in the live hour)
//	OPENTRACE_SEARCH_BENCH_SPARSE=144   older sparse hours, so a 7d window spans 168 segments
//	OPENTRACE_SEARCH_BENCH_SPARSE_ROWS=10000
//	OPENTRACE_SEARCH_BENCH_ITERS=20
//	OPENTRACE_SEARCH_BENCH_LIVE_SEAL=10m progressive live sealing, as the server
//	                                    default; "off" leaves the live hour in the WAL
//	OPENTRACE_SEARCH_BENCH_LIVE_TAIL=0  live rows ingested after the sealer caught up, left
//	                                    in the WAL (the worst steady state is LiveSealEntries-1)
//	OPENTRACE_SEARCH_BENCH_OUT=path     also write the results as JSON
const (
	searchBenchEnv       = "OPENTRACE_SEARCH_BENCH"
	searchBenchRareEvery = 200003
	searchBenchLimit     = 50
	// searchBenchDefaultLiveSeal mirrors the server's OPENTRACE_LIVE_SEAL_INTERVAL default.
	searchBenchDefaultLiveSeal = 10 * time.Minute
)

var searchBenchServices = []string{"api", "web", "worker", "checkout", "billing", "search", "auth", "notifier"}

type searchBenchConfig struct {
	hours, rows, sparseHours, sparseRows, iters int
}

func searchBenchEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= 0 {
		return v
	}
	return def
}

func loadSearchBenchConfig() searchBenchConfig {
	return searchBenchConfig{
		hours:       searchBenchEnvInt(searchBenchEnv+"_HOURS", 24),
		rows:        searchBenchEnvInt(searchBenchEnv+"_ROWS", 120000),
		sparseHours: searchBenchEnvInt(searchBenchEnv+"_SPARSE", 144),
		sparseRows:  searchBenchEnvInt(searchBenchEnv+"_SPARSE_ROWS", 10000),
		iters:       searchBenchEnvInt(searchBenchEnv+"_ITERS", 20),
	}
}

// searchBenchTraceID and searchBenchRequestID are deterministic so a query can
// name a row that exists without the generator having to remember it.
func searchBenchTraceID(hour int64, i int) string {
	return fmt.Sprintf("%016x%016x", uint64(hour)*0x9E3779B97F4A7C15, uint64(i)*0xBF58476D1CE4E5B9+1)
}

func searchBenchRequestID(hour int64, i int) string {
	return fmt.Sprintf("req-%d-%08d", hour, i)
}

// searchBenchEntry builds row i of an hour: half requests, a mix of app logs,
// ~5% errors, a unique trace and request id per row, and a token that appears
// once every searchBenchRareEvery rows across the whole store.
func searchBenchEntry(hour int64, i, n int, global int) chunk.Entry {
	ts := hour*3600_000 + int64(i)*3600_000/int64(n)
	svc := searchBenchServices[(i*7+int(hour))%len(searchBenchServices)]
	e := chunk.Entry{
		Ts: ts, ReceivedAt: ts, Service: svc, Env: "production", Host: fmt.Sprintf("%s-%d", svc, i%4),
		TraceID: searchBenchTraceID(hour, i), RequestID: searchBenchRequestID(hour, i),
		UserID: fmt.Sprintf("user-%d", i%5000), Level: "info",
		Body: []byte(fmt.Sprintf(`{"metadata":{"region":"eu-west-1","pod":"%s-%d"}}`, svc, i%4)),
	}
	switch r := i % 100; {
	case r < 5:
		e.Level, e.ErrorClass = "error", "PaymentError"
		e.Message = fmt.Sprintf("payment failed for order %d: card declined", i)
		e.ErrorFingerprint = fmt.Sprintf("fp-%d", i%40)
	case r < 15:
		e.Level = "warn"
		e.Message = fmt.Sprintf("slow query on orders took %dms", 200+i%900)
	case r < 30:
		e.Level = "debug"
		e.Message = fmt.Sprintf("cache lookup for tenant %d hit=%t", i%300, i%3 == 0)
	case r < 80:
		e.Kind, e.EventType, e.Method = "request", "http.request", "GET"
		e.Path = fmt.Sprintf("/api/v1/orders/%d", i%10000)
		e.Handler, e.Status, e.DurationMs = "OrdersController#show", 200, 5+i%400
		e.Message = fmt.Sprintf("GET %s completed 200 in %dms", e.Path, e.DurationMs)
	default:
		e.Message = fmt.Sprintf("user %d signed in from 10.0.%d.%d", i%5000, i%256, (i/256)%256)
	}
	if global%searchBenchRareEvery == 7 {
		e.Message = "deadlock detected in ledger reconciliation " + e.Message
	}
	e.ID = IDForPosition(hour, i)
	return e
}

// writeSearchBenchHour writes one hour's WAL and seals it into a segment.
func writeSearchBenchHour(dataDir string, hour int64, n, globalBase int) error {
	dir := filepath.Join(dataDir, SegmentDirName(hour))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "sealing_"+SegmentDirName(hour)+".wal")
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	var buf []byte
	for i := 0; i < n; i++ {
		e := searchBenchEntry(hour, i, n, globalBase+i)
		buf = wal.AppendEntry(buf[:0], &e)
		if _, err := bw.Write(buf); err != nil {
			f.Close()
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = Seal(path, hour)
	return err
}

// buildSearchBenchSegments seals every historical hour, newest first, in
// parallel. It returns the hours it wrote, dense ones first.
func buildSearchBenchSegments(tb testing.TB, dataDir string, cfg searchBenchConfig, liveHour int64) []int64 {
	tb.Helper()
	type job struct {
		hour         int64
		rows, global int
	}
	var jobs []job
	global := 0
	for h := 1; h <= cfg.hours+cfg.sparseHours; h++ {
		n := cfg.rows
		if h > cfg.hours {
			n = cfg.sparseRows
		}
		jobs = append(jobs, job{hour: liveHour - int64(h), rows: n, global: global})
		global += n
	}
	work := make(chan job)
	errs := make(chan error, len(jobs))
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				errs <- writeSearchBenchHour(dataDir, j.hour, j.rows, j.global)
			}
		}()
	}
	for _, j := range jobs {
		work <- j
	}
	close(work)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			tb.Fatalf("build segment: %v", err)
		}
	}
	hours := make([]int64, len(jobs))
	for i, j := range jobs {
		hours[i] = j.hour
	}
	return hours
}

// ingestSearchBenchLive fills the live hour through the normal ingest path,
// with event times spread over the hour so far. It writes rows [from, to) of
// an n-row hour, so the hour can be filled in steps.
func ingestSearchBenchLive(tb testing.TB, s *Store, liveHour int64, n, from, to int) {
	tb.Helper()
	const batch = 1000
	now := time.Now().UTC().UnixMilli()
	start := max(liveHour*3600_000, now-3600_000)
	for i := from; i < to; i += batch {
		entries := make([]chunk.Entry, 0, batch)
		for j := i; j < min(i+batch, to); j++ {
			e := searchBenchEntry(liveHour, j, n, j)
			e.ID, e.ReceivedAt = 0, 0
			e.Ts = start + int64(j)*(now-start)/int64(n)
			entries = append(entries, e)
		}
		if _, err := s.Ingest(entries); err != nil {
			tb.Fatalf("ingest live: %v", err)
		}
	}
}

type searchBenchQuery struct {
	name   string
	params func(iter int) SearchParams
	// wantHits is the minimum number of rows the query must return, so a
	// regression that answers fast by answering nothing cannot pass as a win.
	wantHits int
}

func searchBenchQueries(cfg searchBenchConfig, hours []int64, now time.Time) []searchBenchQuery {
	window := func(d time.Duration, p SearchParams) SearchParams {
		start := now.Add(-d)
		end := now
		p.Start, p.End, p.Limit = &start, &end, searchBenchLimit
		return p
	}
	rng := rand.New(rand.NewSource(1))
	pick := func() (int64, int) {
		// The oldest dense hour straddles the 24h window edge; pick from the
		// hours wholly inside it so every lookup names a row in range.
		dense := hours[:max(1, min(cfg.hours, len(hours))-1)]
		return dense[rng.Intn(len(dense))], rng.Intn(cfg.rows)
	}
	day := 24 * time.Hour
	return []searchBenchQuery{
		{"latest 50, 1h", func(int) SearchParams { return window(time.Hour, SearchParams{}) }, searchBenchLimit},
		{"latest 50, 24h", func(int) SearchParams { return window(day, SearchParams{}) }, searchBenchLimit},
		{"latest 50, 7d", func(int) SearchParams { return window(7*day, SearchParams{}) }, searchBenchLimit},
		{"fts common, 24h", func(int) SearchParams { return window(day, SearchParams{Query: "completed"}) }, searchBenchLimit},
		{"fts rare, 24h", func(int) SearchParams { return window(day, SearchParams{Query: "deadlock"}) }, 1},
		{"service+error, 24h", func(int) SearchParams {
			return window(day, SearchParams{Service: "checkout", Level: "error"})
		}, searchBenchLimit},
		{"trace_id, 24h", func(int) SearchParams {
			h, i := pick()
			return window(day, SearchParams{TraceID: searchBenchTraceID(h, i)})
		}, 1},
		{"request_id, 24h", func(int) SearchParams {
			h, i := pick()
			return window(day, SearchParams{RequestID: searchBenchRequestID(h, i)})
		}, 1},
	}
}

type searchBenchResult struct {
	Name     string  `json:"name"`
	ColdMs   float64 `json:"cold_ms"`
	P50Ms    float64 `json:"p50_ms"`
	P95Ms    float64 `json:"p95_ms"`
	AllocMB  float64 `json:"alloc_mb_per_op"`
	Returned int     `json:"returned"`
}

// runSearchBenchQuery runs one query iters+1 times; the first run is reported
// as cold and excluded from the percentiles.
func runSearchBenchQuery(tb testing.TB, s *Store, q searchBenchQuery, iters int) searchBenchResult {
	tb.Helper()
	var durs []time.Duration
	var alloc uint64
	res := searchBenchResult{Name: q.name}
	for it := 0; it <= iters; it++ {
		params := q.params(it)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		t0 := time.Now()
		out, err := s.Search(params)
		d := time.Since(t0)
		runtime.ReadMemStats(&after)
		if err != nil {
			tb.Fatalf("%s: %v", q.name, err)
		}
		if len(out.Entries) < q.wantHits {
			tb.Fatalf("%s: returned %d rows, want at least %d", q.name, len(out.Entries), q.wantHits)
		}
		res.Returned = len(out.Entries)
		if it == 0 {
			res.ColdMs = ms(d)
			continue
		}
		durs = append(durs, d)
		alloc += after.TotalAlloc - before.TotalAlloc
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	res.P50Ms = ms(durs[len(durs)/2])
	res.P95Ms = ms(durs[min(len(durs)-1, len(durs)*95/100)])
	res.AllocMB = float64(alloc) / float64(iters) / (1 << 20)
	return res
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// TestSearchLatencyReport prints p50/p95 latency and allocation for the
// agent-facing search shapes over a multi-day store.
func TestSearchLatencyReport(t *testing.T) {
	if os.Getenv(searchBenchEnv) == "" || testing.Short() {
		t.Skip("set " + searchBenchEnv + "=1 to build the multi-day store and report search latency")
	}
	cfg := loadSearchBenchConfig()
	dataDir := t.TempDir()
	liveHour := SegmentHourFromTime(time.Now().UTC())

	t0 := time.Now()
	hours := buildSearchBenchSegments(t, dataDir, cfg, liveHour)
	s := openSearchBenchStore(t, dataDir, searchBenchLiveSeal(t))
	tail := min(searchBenchEnvInt(searchBenchEnv+"_LIVE_TAIL", 0), cfg.rows)
	ingestSearchBenchLive(t, s, s.writer.SegmentHour(), cfg.rows, 0, cfg.rows-tail)
	if s.opts.LiveSealInterval > 0 {
		waitLiveSealCaughtUp(t, s)
	}
	ingestSearchBenchLive(t, s, s.writer.SegmentHour(), cfg.rows, cfg.rows-tail, cfg.rows)
	s.sealMu.Lock() // a seal the tail kicked off finishes before timing starts
	s.sealMu.Unlock()
	t.Logf("built %d sealed hours + %d live rows (%d unchunked) in %s",
		len(hours), cfg.rows, s.unchunkedRows(), time.Since(t0).Round(time.Second))

	now := time.Now().UTC()
	var results []searchBenchResult
	var b strings.Builder
	fmt.Fprintf(&b, "\n%-20s %10s %10s %10s %12s %6s\n", "query", "cold ms", "p50 ms", "p95 ms", "alloc MB/op", "rows")
	for _, q := range searchBenchQueries(cfg, hours, now) {
		r := runSearchBenchQuery(t, s, q, cfg.iters)
		results = append(results, r)
		fmt.Fprintf(&b, "%-20s %10.2f %10.2f %10.2f %12.2f %6d\n", r.Name, r.ColdMs, r.P50Ms, r.P95Ms, r.AllocMB, r.Returned)
	}
	t.Log(b.String())
	if out := os.Getenv(searchBenchEnv + "_OUT"); out != "" {
		data, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(out, data, 0o644); err != nil {
			t.Fatalf("write results: %v", err)
		}
	}
}

// searchBenchLiveSeal is the live-seal interval the report runs with: the
// server default unless OPENTRACE_SEARCH_BENCH_LIVE_SEAL overrides it.
func searchBenchLiveSeal(tb testing.TB) time.Duration {
	raw := os.Getenv(searchBenchEnv + "_LIVE_SEAL")
	switch raw {
	case "":
		return searchBenchDefaultLiveSeal
	case "off", "0":
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		tb.Fatalf("%s_LIVE_SEAL=%q: %v", searchBenchEnv, raw, err)
	}
	return d
}

func openSearchBenchStore(tb testing.TB, dataDir string, liveSeal time.Duration) *Store {
	tb.Helper()
	opts := DefaultOptions()
	opts.LiveSealInterval = liveSeal
	s, err := NewStore(dataDir, opts)
	if err != nil {
		tb.Fatalf("NewStore: %v", err)
	}
	tb.Cleanup(func() { s.Close() })
	return s
}
