package opentrace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Handler returns a slog.Handler that ships records at or above Config.Level
// to OpenTrace and also passes every record to next, so local output keeps
// working. next may be nil to ship only.
//
// Records written with a request context (slog.InfoContext(r.Context(), ...))
// inside Middleware carry that request's ids. Root-level attributes named
// user_id, tenant_id, session_id, trace_id or request_id fill the matching
// columns; an error-valued attribute on a record at Error or above fills
// error_class and error_message. Everything else lands in the searchable body.
func (c *Client) Handler(next slog.Handler) slog.Handler {
	return &handler{c: c, next: next}
}

// Logger returns a logger that writes text to stderr and ships to OpenTrace.
func (c *Client) Logger() *slog.Logger {
	return slog.New(c.Handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: c.cfg.Level})))
}

type handler struct {
	c      *Client
	next   slog.Handler
	preset []slog.Attr
	groups []string
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	if h.ships(level) {
		return true
	}
	return h.next != nil && h.next.Enabled(ctx, level)
}

func (h *handler) ships(level slog.Level) bool {
	return h.c.enabled && level >= h.c.cfg.Level.Level()
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	h2 := *h
	h2.preset = append(slices.Clip(h.preset), wrapGroups(h.groups, attrs)...)
	if h.next != nil {
		h2.next = h.next.WithAttrs(attrs)
	}
	return &h2
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	h2 := *h
	h2.groups = append(slices.Clip(h.groups), name)
	if h.next != nil {
		h2.next = h.next.WithGroup(name)
	}
	return &h2
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	var nextErr error
	if h.next != nil && h.next.Enabled(ctx, r.Level) {
		nextErr = h.next.Handle(ctx, r.Clone())
	}
	if h.ships(r.Level) {
		h.c.enqueue(h.toEntry(ctx, r))
	}
	return nextErr
}

func (h *handler) toEntry(ctx context.Context, r slog.Record) entry {
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	e := entry{
		Ts:      ts.UTC().Format(time.RFC3339Nano),
		Level:   levelName(r.Level),
		Message: r.Message,
		Kind:    "log",
	}
	if e.Message == "" {
		e.Message = "(empty message)"
	}

	attrs := make([]slog.Attr, 0, len(h.preset)+r.NumAttrs())
	attrs = append(attrs, h.preset...)
	var recAttrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		recAttrs = append(recAttrs, a)
		return true
	})
	attrs = append(attrs, wrapGroups(h.groups, recAttrs)...)

	body := map[string]any{}
	var errVal error
	for _, a := range attrs {
		a.Value = a.Value.Resolve()
		if a.Key == "" && a.Value.Kind() != slog.KindGroup {
			continue
		}
		if setColumn(&e, a) {
			continue
		}
		if errVal == nil {
			errVal = findError(a)
		}
		addAttr(body, a)
	}

	if info := infoFrom(ctx); info != nil {
		userID, tenantID, _ := info.snapshot()
		e.TraceID = firstNonEmpty(e.TraceID, info.traceID)
		e.SpanID = info.spanID
		e.RequestID = firstNonEmpty(e.RequestID, info.requestID)
		e.UserID = firstNonEmpty(e.UserID, userID)
		e.TenantID = firstNonEmpty(e.TenantID, tenantID)
	}

	if r.Level >= slog.LevelError && errVal != nil {
		e.ErrorClass = errorClass(errVal)
		e.ErrorMessage = errVal.Error()
	}
	if r.Level >= slog.LevelWarn && r.PC != 0 {
		frame, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		e.SourceFile = trimSourcePath(frame.File)
		e.SourceLine = frame.Line
	}
	e.Body = encodeBody(body)
	return e
}

// setColumn routes the well-known root-level attributes to their columns.
func setColumn(e *entry, a slog.Attr) bool {
	if a.Value.Kind() == slog.KindGroup {
		return false
	}
	dst := map[string]*string{
		"user_id":    &e.UserID,
		"tenant_id":  &e.TenantID,
		"session_id": &e.SessionID,
		"trace_id":   &e.TraceID,
		"request_id": &e.RequestID,
	}[a.Key]
	if dst == nil {
		return false
	}
	*dst = a.Value.String()
	return true
}

// findError returns the first error-valued attribute, looking inside groups.
func findError(a slog.Attr) error {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindAny:
		err, _ := v.Any().(error)
		return err
	case slog.KindGroup:
		for _, ga := range v.Group() {
			if err := findError(ga); err != nil {
				return err
			}
		}
	}
	return nil
}

func wrapGroups(groups []string, attrs []slog.Attr) []slog.Attr {
	for i := len(groups) - 1; i >= 0 && len(attrs) > 0; i-- {
		attrs = []slog.Attr{{Key: groups[i], Value: slog.GroupValue(attrs...)}}
	}
	return attrs
}

func addAttr(m map[string]any, a slog.Attr) {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		target := m
		if a.Key != "" {
			sub, ok := m[a.Key].(map[string]any)
			if !ok {
				sub = map[string]any{}
				m[a.Key] = sub
			}
			target = sub
		}
		for _, ga := range v.Group() {
			addAttr(target, ga)
		}
		return
	}
	m[a.Key] = attrValue(v)
}

func attrValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	}
	x := v.Any()
	switch x := x.(type) {
	case error:
		return x.Error()
	case json.Marshaler:
		if raw, err := x.MarshalJSON(); err == nil && json.Valid(raw) {
			return json.RawMessage(raw)
		}
	case fmt.Stringer:
		return x.String()
	}
	if raw, err := json.Marshal(x); err == nil {
		return json.RawMessage(raw)
	}
	return fmt.Sprintf("%+v", x)
}

func encodeBody(body map[string]any) map[string]json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(body))
	for k, v := range body {
		raw, err := json.Marshal(v)
		if err != nil {
			raw, _ = json.Marshal(fmt.Sprintf("%+v", v))
		}
		out[k] = raw
	}
	return out
}

func levelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warn"
	case l < slog.LevelError+4:
		return "error"
	default:
		return "fatal"
	}
}

// errorClass names the error's concrete type, looking through the wrappers
// errors.New and fmt.Errorf produce, which say nothing about what failed.
func errorClass(err error) string {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if !isGenericError(e) {
			return typeName(e)
		}
	}
	return "error"
}

func isGenericError(err error) bool {
	switch typeName(err) {
	case "*errors.errorString", "*fmt.wrapError", "*fmt.wrapErrors", "*errors.joinError":
		return true
	}
	return false
}

func typeName(v any) string {
	t := reflect.TypeOf(v)
	if t == nil {
		return "error"
	}
	return t.String()
}

var mainModulePath, mainPackagePath = func() (string, string) {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Main.Path, info.Path
	}
	return "", ""
}()

// moduleRoot is the directory the main module was built from, recovered by
// detectModuleRoot. Paths under it are reported relative to it.
var moduleRoot atomic.Value

// detectModuleRoot finds main.main on the calling stack (New is normally
// called from it) and strips the main package's directory within the module
// from its file path, leaving the module root as it was on the build machine.
// That works wherever the binary later runs, unlike the working directory.
func detectModuleRoot() {
	if moduleRoot.Load() != nil || mainModulePath == "" {
		return
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(mainPackagePath, mainModulePath), "/")
	pcs := make([]uintptr, maxStackFrames)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if f.Function == "main.main" {
			dir := filepath.ToSlash(filepath.Dir(f.File))
			if rel != "" {
				dir = strings.TrimSuffix(dir, "/"+rel)
			}
			if !strings.HasPrefix(dir, mainModulePath) {
				moduleRoot.Store(dir)
			}
			return
		}
		if !more {
			return
		}
	}
}

// trimSourcePath makes a file path module-relative where it can, so the agent
// can open it in the repository: -trimpath builds report module-qualified
// paths, ordinary builds absolute ones under the build directory.
func trimSourcePath(file string) string {
	file = filepath.ToSlash(file)
	if mainModulePath != "" && strings.HasPrefix(file, mainModulePath+"/") {
		return strings.TrimPrefix(file, mainModulePath+"/")
	}
	if root, _ := moduleRoot.Load().(string); root != "" && strings.HasPrefix(file, root+"/") {
		return strings.TrimPrefix(file, root+"/")
	}
	return file
}
