package mcp

import (
	"context"
	"log/slog"
	"regexp"
	"strings"

	"github.com/adham90/opentrace/pkg/store"
)

// Stack trace regex patterns for various languages.
var (
	rubyBacktraceRe   = regexp.MustCompile(`([^\s:]+\.\w+):\d+`)
	goBacktraceRe     = regexp.MustCompile(`([^\s]+\.go):\d+`)
	jsBacktraceRe     = regexp.MustCompile(`\(([^)]+\.[jt]sx?):\d+:\d+\)`)
	pythonBacktraceRe = regexp.MustCompile(`File "([^"]+\.py)", line \d+`)
)

// knownExtensions filters out non-source files.
var knownExtensions = map[string]bool{
	".rb": true, ".go": true, ".js": true, ".ts": true,
	".jsx": true, ".tsx": true, ".py": true, ".java": true,
	".rs": true, ".ex": true, ".exs": true, ".php": true,
}

// ExtractFilePaths returns unique source file paths from a backtrace string.
func ExtractFilePaths(backtrace string) []string {
	seen := make(map[string]bool)
	var result []string

	patterns := []*regexp.Regexp{rubyBacktraceRe, goBacktraceRe, jsBacktraceRe, pythonBacktraceRe}
	for _, pat := range patterns {
		for _, match := range pat.FindAllStringSubmatch(backtrace, -1) {
			if len(match) < 2 {
				continue
			}
			path := match[1]

			// Skip vendor/stdlib paths
			if strings.Contains(path, "/vendor/") ||
				strings.Contains(path, "/node_modules/") ||
				strings.Contains(path, "/gems/") ||
				strings.Contains(path, "/site-packages/") {
				continue
			}

			// Check extension
			hasKnownExt := false
			for ext := range knownExtensions {
				if strings.HasSuffix(path, ext) {
					hasKnownExt = true
					break
				}
			}
			if !hasKnownExt {
				continue
			}

			if !seen[path] {
				seen[path] = true
				result = append(result, path)
			}
		}
	}

	return result
}

// PopulateFromErrorLog extracts file paths from a log entry's backtrace
// and increments error counts on the corresponding code entities.
func PopulateFromErrorLog(ctx context.Context, ces store.CodeEntityStore, entry store.LogEntry) {
	if ces == nil {
		return
	}
	for _, path := range ErrorLogFilePaths(entry) {
		if err := ces.IncrementError(ctx, store.CodeEntityFile, path, entry.Service); err != nil {
			slog.Debug("code_entity_populator: IncrementError failed", "error", err, "file", path)
		}
	}
}

// ErrorLogFilePaths returns the source files an error log points at, each
// once: its source_file first, then the project files in its backtrace.
func ErrorLogFilePaths(entry store.LogEntry) []string {
	var paths []string
	if entry.SourceFile != "" {
		paths = append(paths, entry.SourceFile)
	}
	backtrace, _ := entry.Metadata["backtrace"].(string)
	if backtrace == "" {
		return paths
	}
	for _, path := range ExtractFilePaths(backtrace) {
		if path != entry.SourceFile {
			paths = append(paths, path)
		}
	}
	return paths
}

// CodeEntityErrorHits counts, per (file, service), how many of a batch's
// error/fatal entries point at each source file — the batched equivalent of
// calling PopulateFromErrorLog on each of them.
func CodeEntityErrorHits(entries []store.LogEntry) []store.CodeEntityErrorHit {
	type key struct{ path, service string }
	var hits []store.CodeEntityErrorHit
	index := make(map[key]int)
	for i := range entries {
		e := &entries[i]
		if e.Level != "error" && e.Level != "fatal" {
			continue
		}
		for _, path := range ErrorLogFilePaths(*e) {
			k := key{path, e.Service}
			if at, ok := index[k]; ok {
				hits[at].Count++
				continue
			}
			index[k] = len(hits)
			hits = append(hits, store.CodeEntityErrorHit{
				EntityType: store.CodeEntityFile,
				EntityName: path,
				Service:    e.Service,
				Count:      1,
			})
		}
	}
	return hits
}
