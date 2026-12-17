// Package opentrace ships logs, request timings and panics from a Go program
// to an OpenTrace server. It depends only on the standard library.
//
// Typical setup, in main:
//
//	ot := opentrace.New(opentrace.Config{Service: "api"})
//	defer ot.Close()
//	slog.SetDefault(ot.Logger())
//	http.ListenAndServe(":8080", ot.Middleware(mux))
//
// The endpoint and API key come from OPENTRACE_URL and OPENTRACE_API_KEY.
// Without OPENTRACE_URL the client is a no-op, so local development needs no
// server. Sending never blocks the caller: entries are buffered, batched and
// posted from one background goroutine, and dropped when the buffer is full.
package opentrace

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultBatchSize     = 500
	defaultFlushInterval = time.Second
	defaultBufferSize    = 10000
	defaultCloseTimeout  = 5 * time.Second
	ingestPath           = "/api/v2/logs"
)

// Config configures a Client. Every field is optional; empty fields fall back
// to the environment and then to the defaults noted on each field.
type Config struct {
	// Endpoint is the OpenTrace server URL, e.g. https://trace.example.com.
	// Default: $OPENTRACE_URL. Empty disables sending.
	Endpoint string
	// APIKey authenticates ingest. Default: $OPENTRACE_API_KEY.
	APIKey string
	// Service names this program. Default: $OPENTRACE_SERVICE, else the
	// executable name.
	Service string
	// Env is the deployment environment. Default: $OPENTRACE_ENV; the server
	// assumes production when empty.
	Env string
	// Version identifies the build. Default: $OPENTRACE_VERSION, else the VCS
	// revision stamped into the binary by the Go toolchain.
	Version string
	// Level is the minimum level shipped by the slog handler. Default: Info.
	Level slog.Leveler
	// BatchSize is the maximum number of entries per request. Default: 500.
	BatchSize int
	// FlushInterval is the maximum time an entry waits before being sent.
	// Default: 1s.
	FlushInterval time.Duration
	// BufferSize is how many entries may wait in memory. Entries arriving
	// while it is full are dropped and counted. Default: 10000.
	BufferSize int
	// SkipPaths lists request paths the middleware does not record when they
	// succeed. Default: /healthz, /health, /readyz, /livez, /favicon.ico.
	SkipPaths []string
	// HTTPClient sends the batches. Default: a client with a 10s timeout.
	HTTPClient *http.Client
	// OnError receives delivery failures. Default: a rate-limited line on
	// stderr.
	OnError func(error)
}

// Client buffers entries and sends them to the server. It is safe for
// concurrent use. The zero value is not usable; call New.
type Client struct {
	cfg      Config
	enabled  bool
	url      string
	host     string
	skip     map[string]bool
	ch       chan entry
	flushReq chan chan struct{}
	done     chan struct{}
	stopped  atomic.Bool
	dropped  atomic.Int64
	sent     atomic.Int64
	wg       sync.WaitGroup
	once     sync.Once

	errMu   sync.Mutex
	lastErr time.Time
}

// New returns a started Client. It never fails: a missing endpoint yields a
// client that records nothing, so the same code runs with and without a server.
func New(cfg Config) *Client {
	detectModuleRoot()
	cfg = withDefaults(cfg)
	c := &Client{
		cfg:      cfg,
		enabled:  cfg.Endpoint != "",
		url:      ingestURL(cfg.Endpoint),
		skip:     make(map[string]bool, len(cfg.SkipPaths)),
		ch:       make(chan entry, cfg.BufferSize),
		flushReq: make(chan chan struct{}),
		done:     make(chan struct{}),
	}
	c.host, _ = os.Hostname()
	for _, p := range cfg.SkipPaths {
		c.skip[p] = true
	}
	if !c.enabled {
		fmt.Fprintln(os.Stderr, "opentrace: OPENTRACE_URL is not set; telemetry is disabled")
		return c
	}
	c.wg.Add(1)
	go c.loop()
	return c
}

func withDefaults(cfg Config) Config {
	cfg.Endpoint = firstNonEmpty(cfg.Endpoint, os.Getenv("OPENTRACE_URL"))
	cfg.APIKey = firstNonEmpty(cfg.APIKey, os.Getenv("OPENTRACE_API_KEY"))
	cfg.Service = firstNonEmpty(cfg.Service, os.Getenv("OPENTRACE_SERVICE"), filepath.Base(os.Args[0]))
	cfg.Env = firstNonEmpty(cfg.Env, os.Getenv("OPENTRACE_ENV"))
	cfg.Version = firstNonEmpty(cfg.Version, os.Getenv("OPENTRACE_VERSION"), buildRevision())
	if cfg.Level == nil {
		cfg.Level = slog.LevelInfo
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultFlushInterval
	}
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = defaultBufferSize
	}
	if cfg.SkipPaths == nil {
		cfg.SkipPaths = []string{"/healthz", "/health", "/readyz", "/livez", "/favicon.ico"}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return cfg
}

func ingestURL(endpoint string) string {
	endpoint = strings.TrimRight(endpoint, "/")
	if endpoint == "" || strings.HasSuffix(endpoint, ingestPath) {
		return endpoint
	}
	return endpoint + ingestPath
}

func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Enabled reports whether the client sends anything.
func (c *Client) Enabled() bool { return c.enabled }

// Dropped returns how many entries were discarded because the buffer was full
// or the server rejected them.
func (c *Client) Dropped() int64 { return c.dropped.Load() }

// Sent returns how many entries the server accepted.
func (c *Client) Sent() int64 { return c.sent.Load() }

// Flush sends everything buffered so far and waits for it, or for ctx.
func (c *Client) Flush(ctx context.Context) error {
	if !c.enabled || c.stopped.Load() {
		return nil
	}
	ack := make(chan struct{})
	select {
	case c.flushReq <- ack:
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown stops accepting entries, sends what is buffered and waits for it,
// or for ctx.
func (c *Client) Shutdown(ctx context.Context) error {
	c.once.Do(func() {
		c.stopped.Store(true)
		close(c.done)
	})
	finished := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close is Shutdown with a 5 second limit, for use with defer.
func (c *Client) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
	defer cancel()
	return c.Shutdown(ctx)
}

func (c *Client) enqueue(e entry) {
	if !c.enabled || c.stopped.Load() {
		return
	}
	e.Service = c.cfg.Service
	e.Env = c.cfg.Env
	e.Version = c.cfg.Version
	e.Host = c.host
	select {
	case c.ch <- e:
	default:
		c.dropped.Add(1)
	}
}

func (c *Client) reportError(err error) {
	if c.cfg.OnError != nil {
		c.cfg.OnError(err)
		return
	}
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if time.Since(c.lastErr) < 30*time.Second {
		return
	}
	c.lastErr = time.Now()
	fmt.Fprintf(os.Stderr, "opentrace: %v (dropped so far: %d)\n", err, c.dropped.Load())
}
