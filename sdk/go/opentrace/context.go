package opentrace

import (
	"context"
	"encoding/json"
	"math"
	"sync"
)

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func setBody(e *entry, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	if e.Body == nil {
		e.Body = map[string]json.RawMessage{}
	}
	e.Body[key] = raw
}

type ctxKey struct{}

// requestInfo is attached to the request context by Middleware so that log
// lines written while handling it carry the same request and trace ids.
type requestInfo struct {
	traceID      string
	spanID       string
	parentSpanID string
	requestID    string

	mu       sync.Mutex
	userID   string
	tenantID string
	route    string
	calls    callStats
}

// callStats accumulates the database queries and outbound HTTP calls made
// while handling one request or job. Totals count every call; the detail
// arrays keep the first maxCapturedCalls so a runaway loop cannot grow a row
// without bound.
type callStats struct {
	dbMs, extMs     float64
	dbCount         int
	extCount        int
	sql             []map[string]any
	http            []map[string]any
	fingerprintSeen map[string]int
}

const (
	maxCapturedCalls = 50
	// nPlusOneThreshold is how many runs of one query shape in a single
	// request count as an N+1 pattern.
	nPlusOneThreshold = 5
)

func (info *requestInfo) addQuery(q map[string]any, fingerprint string, ms float64) {
	info.mu.Lock()
	defer info.mu.Unlock()
	s := &info.calls
	s.dbMs += ms
	s.dbCount++
	if s.fingerprintSeen == nil {
		s.fingerprintSeen = map[string]int{}
	}
	s.fingerprintSeen[fingerprint]++
	if len(s.sql) < maxCapturedCalls {
		s.sql = append(s.sql, q)
	}
}

func (info *requestInfo) addHTTPCall(call map[string]any, ms float64) {
	info.mu.Lock()
	defer info.mu.Unlock()
	s := &info.calls
	s.extMs += ms
	s.extCount++
	if len(s.http) < maxCapturedCalls {
		s.http = append(s.http, call)
	}
}

// applyCalls copies the accumulated call statistics onto a request or job row.
func (info *requestInfo) applyCalls(e *entry) {
	info.mu.Lock()
	defer info.mu.Unlock()
	s := &info.calls
	e.DbMs, e.DbCount = round2(s.dbMs), s.dbCount
	e.ExtMs, e.ExtCount = round2(s.extMs), s.extCount
	for _, n := range s.fingerprintSeen {
		if n > 1 {
			e.DupQueries += n - 1
		}
		if n >= nPlusOneThreshold {
			e.NPlusOne = true
		}
	}
	if len(s.sql) > 0 {
		setBody(e, "sql", s.sql)
	}
	if len(s.http) > 0 {
		setBody(e, "http", s.http)
	}
}

func infoFrom(ctx context.Context) *requestInfo {
	if ctx == nil {
		return nil
	}
	info, _ := ctx.Value(ctxKey{}).(*requestInfo)
	return info
}

// SetUser records the end user behind this request. It lands on the request
// row and every log line written with this context, and drives the "users
// affected" count on errors. Pass an opaque id, not an email address.
func SetUser(ctx context.Context, userID string) {
	if info := infoFrom(ctx); info != nil {
		info.mu.Lock()
		info.userID = userID
		info.mu.Unlock()
	}
}

// SetTenant records the tenant, organisation or account for this request.
func SetTenant(ctx context.Context, tenantID string) {
	if info := infoFrom(ctx); info != nil {
		info.mu.Lock()
		info.tenantID = tenantID
		info.mu.Unlock()
	}
}

// SetRoute overrides the route pattern recorded for this request, for routers
// other than net/http's ServeMux (whose pattern is picked up automatically).
// Use placeholders, e.g. "/users/{id}", so every user shares one endpoint.
func SetRoute(ctx context.Context, route string) {
	if info := infoFrom(ctx); info != nil {
		info.mu.Lock()
		info.route = route
		info.mu.Unlock()
	}
}

// RequestID returns the request id Middleware assigned, or "".
func RequestID(ctx context.Context) string {
	if info := infoFrom(ctx); info != nil {
		return info.requestID
	}
	return ""
}

// TraceID returns the trace id of the current request, or "".
func TraceID(ctx context.Context) string {
	if info := infoFrom(ctx); info != nil {
		return info.traceID
	}
	return ""
}

func (info *requestInfo) snapshot() (userID, tenantID, route string) {
	info.mu.Lock()
	defer info.mu.Unlock()
	return info.userID, info.tenantID, info.route
}
