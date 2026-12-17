package opentrace

import (
	"compress/gzip"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type sink struct {
	mu       sync.Mutex
	entries  []map[string]any
	batchIDs []string
	auth     string
}

func newSink(t *testing.T) (*sink, *httptest.Server) {
	t.Helper()
	s := &sink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/logs" {
			http.NotFound(w, r)
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip: %v", err)
				return
			}
			body = zr
		}
		var batch []map[string]any
		if err := json.NewDecoder(body).Decode(&batch); err != nil {
			t.Errorf("decode: %v", err)
		}
		s.mu.Lock()
		s.entries = append(s.entries, batch...)
		s.batchIDs = append(s.batchIDs, r.Header.Get("X-Batch-ID"))
		s.auth = r.Header.Get("Authorization")
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *sink) all() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.entries...)
}

func (s *sink) find(t *testing.T, kind string) map[string]any {
	t.Helper()
	for _, e := range s.all() {
		if e["kind"] == kind {
			return e
		}
	}
	t.Fatalf("no %s entry in %v", kind, s.all())
	return nil
}

func newTestClient(t *testing.T, url string) *Client {
	t.Helper()
	c := New(Config{Endpoint: url, APIKey: "k", Service: "svc", Env: "test", Version: "v1", FlushInterval: time.Hour})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func flush(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDisabledClientIsANoOp(t *testing.T) {
	t.Setenv("OPENTRACE_URL", "")
	c := New(Config{})
	if c.Enabled() {
		t.Fatal("client without endpoint must be disabled")
	}
	called := false
	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	slog.New(c.Handler(nil)).Info("hello")
	if !called {
		t.Fatal("middleware must still call the handler")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSlogEntriesCarryColumnsBodyAndRequestIDs(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	log := slog.New(c.Handler(nil)).With("component", "billing").WithGroup("order")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		SetUser(r.Context(), "u-1")
		err := fmt.Errorf("charging: %w", &fs.PathError{Op: "open", Path: "x", Err: errors.New("boom")})
		log.ErrorContext(r.Context(), "charge failed", "id", 42, "err", err, slog.Group("meta", "attempt", 2))
		w.WriteHeader(http.StatusPaymentRequired)
	})
	rec := httptest.NewRecorder()
	c.Middleware(mux).ServeHTTP(rec, httptest.NewRequest("GET", "/orders/7", nil))
	flush(t, c)

	logEntry := s.find(t, "log")
	reqEntry := s.find(t, "request")
	if logEntry["request_id"] != reqEntry["request_id"] || logEntry["trace_id"] != reqEntry["trace_id"] {
		t.Fatalf("log line not tied to request: %v vs %v", logEntry, reqEntry)
	}
	if rec.Header().Get("X-Request-Id") != reqEntry["request_id"] {
		t.Fatalf("X-Request-Id header %q != %v", rec.Header().Get("X-Request-Id"), reqEntry["request_id"])
	}
	checks := map[string]any{
		"level": "error", "message": "charge failed", "service": "svc", "env": "test", "version": "v1",
		"user_id": "u-1", "error_class": "*fs.PathError",
	}
	for k, want := range checks {
		if logEntry[k] != want {
			t.Errorf("log %s = %v, want %v", k, logEntry[k], want)
		}
	}
	if !strings.HasSuffix(logEntry["source_file"].(string), "opentrace_test.go") {
		t.Errorf("source_file = %v", logEntry["source_file"])
	}
	body := logEntry["body"].(map[string]any)
	if body["component"] != "billing" {
		t.Errorf("preset attr missing from body: %v", body)
	}
	order := body["order"].(map[string]any)
	if order["id"] != float64(42) || order["meta"].(map[string]any)["attempt"] != float64(2) {
		t.Errorf("grouped attrs wrong: %v", order)
	}

	reqChecks := map[string]any{
		"method": "GET", "path": "/orders/7", "route": "/orders/{id}", "status": float64(402),
		"level": "warn", "message": "GET /orders/{id}", "user_id": "u-1", "event_type": "http.request",
	}
	for k, want := range reqChecks {
		if reqEntry[k] != want {
			t.Errorf("request %s = %v, want %v", k, reqEntry[k], want)
		}
	}
	if s.auth != "Bearer k" {
		t.Errorf("auth header = %q", s.auth)
	}
}

func TestMiddlewareRecoversPanics(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]int
		m["x"] = 1
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	flush(t, c)
	e := s.find(t, "request")
	if e["level"] != "error" || e["status"] != float64(500) {
		t.Fatalf("panic row: %v", e)
	}
	if !strings.HasPrefix(e["error_class"].(string), "panic") || !strings.Contains(e["error_message"].(string), "nil map") {
		t.Fatalf("panic error fields: %v / %v", e["error_class"], e["error_message"])
	}
	if !strings.HasSuffix(e["source_file"].(string), "opentrace_test.go") {
		t.Fatalf("panic site = %v", e["source_file"])
	}
	if !strings.Contains(e["body"].(map[string]any)["backtrace"].(string), "goroutine") {
		t.Fatal("backtrace missing")
	}
}

func TestSkipPathsAndTraceparent(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	h.ServeHTTP(httptest.NewRecorder(), req)
	flush(t, c)
	all := s.all()
	if len(all) != 1 {
		t.Fatalf("want only /x recorded, got %v", all)
	}
	if all[0]["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || all[0]["parent_span_id"] != "00f067aa0ba902b7" {
		t.Fatalf("traceparent not honoured: %v", all[0])
	}
}

func TestTransportRecordsOutboundCalls(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	var gotTraceparent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("Traceparent")
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()
	client := &http.Client{Transport: c.Transport(nil)}

	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "GET", upstream.URL+"/v1/thing?token=secret", nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/out", nil))
	flush(t, c)
	e := s.find(t, "request")
	if !strings.Contains(gotTraceparent, e["trace_id"].(string)) {
		t.Fatalf("traceparent %q does not carry trace %v", gotTraceparent, e["trace_id"])
	}
	if e["ext_count"] != float64(1) {
		t.Fatalf("ext_count = %v", e["ext_count"])
	}
	call := e["body"].(map[string]any)["http"].([]any)[0].(map[string]any)
	if call["status"] != float64(418) || strings.Contains(call["url"].(string), "secret") {
		t.Fatalf("http call = %v", call)
	}
}

func TestOpenDBRecordsQueriesAndNPlusOne(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	sql.Register("opentrace-fake", fakeDriver{})
	db, err := OpenDB("opentrace-fake", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 6; i++ {
			if _, err := db.ExecContext(r.Context(), "UPDATE users SET name = 'bob' WHERE id = "+fmt.Sprint(i)); err != nil {
				t.Error(err)
			}
		}
		rows, err := db.QueryContext(r.Context(), "SELECT * FROM orders WHERE id = $1", 3)
		if err != nil {
			t.Error(err)
			return
		}
		rows.Close()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/db", nil))
	flush(t, c)
	e := s.find(t, "request")
	if e["db_count"] != float64(7) || e["n_plus_one"] != true || e["dup_queries"] != float64(5) {
		t.Fatalf("db stats: count=%v n+1=%v dup=%v", e["db_count"], e["n_plus_one"], e["dup_queries"])
	}
	q := e["body"].(map[string]any)["sql"].([]any)[0].(map[string]any)
	if q["raw_sql"] != "UPDATE users SET name = ? WHERE id = ?" || q["table"] != "users" {
		t.Fatalf("query capture = %v", q)
	}
}

func TestStartJob(t *testing.T) {
	s, srv := newSink(t)
	c := newTestClient(t, srv.URL)
	ctx, done := c.StartJob(context.Background(), "SendInvoice", "j-1")
	RecordQuery(ctx, "SELECT 1", time.Millisecond, nil)
	done(errors.New("smtp down"))
	flush(t, c)
	e := s.find(t, "job")
	if e["job_class"] != "SendInvoice" || e["level"] != "error" || e["error_message"] != "smtp down" || e["db_count"] != float64(1) {
		t.Fatalf("job row = %v", e)
	}
}

func TestBufferFullDropsInsteadOfBlocking(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	c := New(Config{Endpoint: srv.URL, BufferSize: 2, BatchSize: 1, FlushInterval: time.Hour})
	log := slog.New(c.Handler(nil))
	start := time.Now()
	for i := 0; i < 100; i++ {
		log.Info("x")
	}
	if time.Since(start) > time.Second {
		t.Fatal("logging blocked on a stalled server")
	}
	if c.Dropped() == 0 {
		t.Fatal("expected drops when the buffer is full")
	}
}

func TestCloseFlushesAndBatchesAreGzipped(t *testing.T) {
	s, srv := newSink(t)
	c := New(Config{Endpoint: srv.URL, FlushInterval: time.Hour})
	log := slog.New(c.Handler(nil))
	for i := 0; i < 50; i++ {
		log.Info("a reasonably long line so the batch crosses the gzip threshold", "i", i)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if n := len(s.all()); n != 50 {
		t.Fatalf("got %d entries after Close, want 50", n)
	}
	if !batchIDPattern(s.batchIDs[0]) {
		t.Fatalf("batch id %q is not a UUID", s.batchIDs[0])
	}
}

func TestNormalizeSQL(t *testing.T) {
	cases := map[string]string{
		"SELECT * FROM t WHERE a = 'it''s' AND b = 12.5": "SELECT * FROM t WHERE a = ? AND b = ?",
		"select  col1\n from t2 where x=$1":              "select col1 from t2 where x=$1",
	}
	for in, want := range cases {
		if got := normalizeSQL(in); got != want {
			t.Errorf("normalizeSQL(%q) = %q, want %q", in, got, want)
		}
	}
}

func batchIDPattern(s string) bool {
	return len(s) == 36 && s[8] == '-' && s[14] == '4'
}

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{}, nil }

type fakeConn struct{}

func (fakeConn) Prepare(query string) (driver.Stmt, error) { return fakeStmt{}, nil }
func (fakeConn) Close() error                              { return nil }
func (fakeConn) Begin() (driver.Tx, error)                 { return nil, errors.New("no tx") }

type fakeStmt struct{}

func (fakeStmt) Close() error                               { return nil }
func (fakeStmt) NumInput() int                              { return -1 }
func (fakeStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (fakeStmt) Query([]driver.Value) (driver.Rows, error)  { return &fakeRows{}, nil }

type fakeRows struct{}

func (*fakeRows) Columns() []string         { return []string{"id"} }
func (*fakeRows) Close() error              { return nil }
func (*fakeRows) Next([]driver.Value) error { return io.EOF }
