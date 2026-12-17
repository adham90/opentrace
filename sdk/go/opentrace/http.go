package opentrace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

const maxStackFrames = 64

// Middleware records one row per request (method, route, status, duration,
// user) and turns a panic into a 500 plus an error with its stack trace. It
// also puts the request and trace ids on the context, so log lines written
// with r.Context() are tied to the request.
//
// The route comes from the net/http ServeMux pattern (Go 1.22+). With another
// router, call SetRoute from a handler or a router middleware.
func (c *Client) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.enabled {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		info := newRequestInfo(r)
		w.Header().Set("X-Request-Id", info.requestID)
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, info))
		rw := &responseWriter{ResponseWriter: w}

		defer func() {
			rec := recover()
			e := c.requestEntry(r, rw, info, start)
			if rec != nil {
				if rec == http.ErrAbortHandler {
					c.enqueue(e)
					panic(rec)
				}
				if !rw.wroteHeader {
					http.Error(rw, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				}
				e.Status = http.StatusInternalServerError
				e.Level = "error"
				addPanic(&e, rec)
			}
			if e.Status < 400 && c.skip[r.URL.Path] {
				return
			}
			c.enqueue(e)
		}()
		next.ServeHTTP(rw, r)
	})
}

func newRequestInfo(r *http.Request) *requestInfo {
	info := &requestInfo{
		requestID: r.Header.Get("X-Request-Id"),
		spanID:    randomHex(8),
	}
	if len(info.requestID) == 0 || len(info.requestID) > 128 {
		info.requestID = randomHex(16)
	}
	if traceID, parent, ok := parseTraceparent(r.Header.Get("Traceparent")); ok {
		info.traceID, info.parentSpanID = traceID, parent
	} else {
		info.traceID = randomHex(16)
	}
	return info
}

// parseTraceparent reads a W3C traceparent header: 00-<32 hex>-<16 hex>-<2 hex>.
func parseTraceparent(h string) (traceID, parentID string, ok bool) {
	parts := strings.Split(strings.TrimSpace(h), "-")
	if len(parts) != 4 || len(parts[1]) != 32 || len(parts[2]) != 16 {
		return "", "", false
	}
	if parts[1] == strings.Repeat("0", 32) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func (c *Client) requestEntry(r *http.Request, rw *responseWriter, info *requestInfo, start time.Time) entry {
	status := rw.status
	if status == 0 {
		status = http.StatusOK
	}
	userID, tenantID, route := info.snapshot()
	if route == "" {
		route = patternRoute(r.Pattern)
	}
	label := route
	if label == "" {
		label = r.URL.Path
	}
	level := "info"
	switch {
	case status >= 500:
		level = "error"
	case status >= 400:
		level = "warn"
	}
	e := entry{
		Ts:           start.UTC().Format(time.RFC3339Nano),
		Level:        level,
		Message:      r.Method + " " + label,
		Kind:         "request",
		EventType:    "http.request",
		TraceID:      info.traceID,
		SpanID:       info.spanID,
		ParentSpanID: info.parentSpanID,
		RequestID:    info.requestID,
		UserID:       userID,
		TenantID:     tenantID,
		Method:       r.Method,
		Path:         r.URL.Path,
		Route:        route,
		Status:       status,
		DurationMs:   float64(time.Since(start).Microseconds()) / 1000,
	}
	info.applyCalls(&e)
	return e
}

// patternRoute turns a ServeMux pattern such as "GET example.com/users/{id}"
// into "/users/{id}".
func patternRoute(pattern string) string {
	if pattern == "" {
		return ""
	}
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		pattern = strings.TrimSpace(pattern[i+1:])
	}
	if i := strings.IndexByte(pattern, '/'); i > 0 {
		pattern = pattern[i:]
	}
	return pattern
}

func addPanic(e *entry, rec any) {
	if err, ok := rec.(runtime.Error); ok {
		e.ErrorClass = "panic: runtime error"
		e.ErrorMessage = err.Error()
	} else if err, ok := rec.(error); ok {
		e.ErrorClass = "panic: " + errorClass(err)
		e.ErrorMessage = err.Error()
	} else {
		e.ErrorClass = "panic"
		e.ErrorMessage = fmt.Sprint(rec)
	}
	if file, line := panicSite(); file != "" {
		e.SourceFile, e.SourceLine = trimSourcePath(file), line
	}
	setBody(e, "backtrace", string(debug.Stack()))
}

// panicSite returns the first frame below runtime.gopanic that is not itself
// in the runtime, which is where the panic was raised.
func panicSite() (string, int) {
	pcs := make([]uintptr, maxStackFrames)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	seenPanic := false
	for {
		f, more := frames.Next()
		switch {
		case f.Function == "runtime.gopanic":
			seenPanic = true
		case seenPanic && !strings.HasPrefix(f.Function, "runtime."):
			return f.File, f.Line
		}
		if !more {
			return "", 0
		}
	}
}

type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *responseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *responseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("opentrace: underlying ResponseWriter does not support hijacking")
}

// Unwrap lets http.ResponseController reach the original writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
