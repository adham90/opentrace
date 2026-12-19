package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/logstore/chunk"
	"github.com/adham90/opentrace/internal/logstore/index"
)

// walSource is one WAL file a query must scan, from the first row a
// progressive seal has not yet written out as chunks.
type walSource struct {
	path     string
	skipRows int   // rows at the head of the file that are already in chunks
	offset   int64 // byte offset of row skipRows
	// file, when set, is an open handle on the WAL that is read instead of
	// path: a reader store pins the owner's WAL so a rotation or seal cannot
	// pull it out from under a query (see reader.go). It is read by offset
	// only and never closed by the query.
	file *os.File
}

// queryView returns the two halves of the searchable world for a time range,
// snapshotted together: the sealed segments overlapping the range — registered
// ones plus the chunked prefix of any hour still being written — and the WAL
// files holding everything not yet in a chunk (the live WAL plus any rotated
// file whose seal has not completed), each starting after its chunked prefix.
//
// Both halves are taken under pendingMu, which rotation, progressive sealing
// and seal registration also hold, so a row is never missing from both halves
// (the old "seal blackout") nor present in both (double counting).
//
// Only a reader store can fail: see readerState.refresh.
func (s *Store) queryView(start, end time.Time) ([]*LoadedSegment, []walSource, error) {
	if s.reader != nil {
		view, srcs, err := s.readerView()
		if err != nil {
			return nil, nil, err
		}
		return view.SegmentsInRange(start, end), srcs, nil
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	segs := s.segments.SegmentsInRange(start, end)
	// A live prefix stands in for WAL rows, and the WAL is scanned whatever
	// the window (an event time can lag its arrival hour arbitrarily), so the
	// prefix is too; its chunks' recorded time ranges do the pruning.
	for _, ls := range s.live {
		if ls.view != nil {
			segs = append(segs, ls.view)
		}
	}
	return segs, s.walPathsLocked(), nil
}

// walPaths returns every WAL source a query must scan. Caller must not hold
// pendingMu.
func (s *Store) walPaths() []walSource {
	if s.reader != nil {
		// A refresh error concerns sealed segments only; the WAL sources are
		// complete regardless.
		_, srcs, _ := s.readerView()
		return srcs
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return s.walPathsLocked()
}

func (s *Store) walPathsLocked() []walSource {
	srcs := make([]walSource, 0, len(s.pendingSeals)+1)
	hour, path := s.writer.current()
	srcs = append(srcs, s.walSourceLocked(hour, path))
	for hour, p := range s.pendingSeals {
		srcs = append(srcs, s.walSourceLocked(hour, p))
	}
	return srcs
}

// walSourceLocked starts a WAL source after the hour's chunked prefix, if the
// prefix was read from that file. Caller holds pendingMu.
func (s *Store) walSourceLocked(hour int64, path string) walSource {
	if ls := s.live[hour]; ls != nil && ls.walPath == path {
		return walSource{path: path, skipRows: ls.rows, offset: ls.offset}
	}
	return walSource{path: path}
}

// walReadBufferBytes is the read-ahead used when parsing a WAL file.
const walReadBufferBytes = 256 << 10

// isRequestEntry reports whether an entry describes an HTTP request. The label
// can arrive as kind="request" (current SDKs), event_type="http.request" (the
// adapter's own mapping), or as a timed row carrying request identity (older
// rows and SDKs that set their own event_type).
func isRequestEntry(e *chunk.Entry) bool {
	if strings.EqualFold(e.Kind, "request") || strings.EqualFold(e.EventType, "http.request") {
		return true
	}
	return e.DurationMs > 0 && (e.Method != "" || e.Path != "" || e.Handler != "")
}

// handlerMatches reports whether a stored handler satisfies a controller-style
// filter. Handlers are stored framework-agnostically as "Controller#action",
// but callers (the MCP performance tool, the UI) filter by the bare controller
// name, which an equality test could never match.
func handlerMatches(stored, want string) bool {
	if strings.EqualFold(stored, want) {
		return true
	}
	if i := strings.Index(stored, "#"); i >= 0 {
		return strings.EqualFold(stored[:i], want)
	}
	return false
}

// messageMatchesQuery applies the inverted index's semantics (lowercased tokens,
// all tokens must be present, order-independent) to a raw message, so unsealed
// rows answer a full-text query the same way sealed chunks do.
func messageMatchesQuery(message, query string) bool {
	return messageMatchesTokens(message, index.TokenizeUnique(query))
}

// maxFastQueryTokens bounds the query size the allocation-free matcher tracks
// in a bitmask.
const maxFastQueryTokens = 64

// messageMatchesTokens is messageMatchesQuery with the query already
// tokenized. The live hour is matched row by row, and tokenizing every message
// into a fresh slice and set made a full-text search of a busy live hour the
// slowest query in the engine; an ASCII message is now matched in place.
func messageMatchesTokens(message string, tokens []string) bool {
	if len(tokens) == 0 {
		// The index yields no postings for such a query and matches nothing;
		// match nothing here too rather than falling back to substring.
		return false
	}
	if len(tokens) <= maxFastQueryTokens && isASCII(message) {
		return asciiMessageHasTokens(message, tokens)
	}
	have := make(map[string]struct{})
	for _, t := range index.Tokenize(message) {
		have[t] = struct{}{}
	}
	for _, t := range tokens {
		if _, ok := have[t]; !ok {
			return false
		}
	}
	return true
}

// asciiMessageHasTokens applies index.Tokenize's rules — split on anything but
// letters, digits, '_' and '-', lowercase, drop tokens under two bytes — to an
// ASCII message without allocating, and reports whether every token occurs.
func asciiMessageHasTokens(message string, tokens []string) bool {
	var found uint64
	all := uint64(1)<<len(tokens) - 1
	if len(tokens) == maxFastQueryTokens {
		all = ^uint64(0)
	}
	for i := 0; i < len(message); {
		for i < len(message) && !isTokenByte(message[i]) {
			i++
		}
		start := i
		for i < len(message) && isTokenByte(message[i]) {
			i++
		}
		if i-start < 2 {
			continue
		}
		word := message[start:i]
		for k, t := range tokens {
			if found&(1<<k) == 0 && asciiEqualLower(word, t) {
				found |= 1 << k
			}
		}
		if found == all {
			return true
		}
	}
	return false
}

func isTokenByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// asciiEqualLower reports whether ASCII word lowercases to lower.
func asciiEqualLower(word, lower string) bool {
	if len(word) != len(lower) {
		return false
	}
	for i := 0; i < len(word); i++ {
		c := word[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

// matchesMetadata reports whether the entry's body metadata satisfies every
// key/value pair in filter. The filter reaches the engine from the MCP
// metadata_filter argument; it used to be dropped silently, so a narrow query
// came back with every row and read as the answer.
func matchesMetadata(e *chunk.Entry, filter map[string]string) bool {
	if len(filter) == 0 {
		return true
	}
	meta := entryMetadata(e)
	if meta == nil {
		return false
	}
	for k, want := range filter {
		got, ok := meta[k]
		if !ok || fmt.Sprintf("%v", got) != want {
			return false
		}
	}
	return true
}

// entryMetadata decodes the "metadata" object from an entry's body blob.
func entryMetadata(e *chunk.Entry) map[string]any {
	if len(e.Body) == 0 {
		return nil
	}
	var body map[string]any
	if err := json.Unmarshal(e.Body, &body); err != nil {
		return nil
	}
	if meta, ok := body["metadata"].(map[string]any); ok {
		return meta
	}
	return nil
}

// matchesExclude rejects entries whose field value appears in a comma-separated
// exclusion list (field -> "a,b,c").
func matchesExclude(e *chunk.Entry, exclude map[string]string) bool {
	for field, list := range exclude {
		value := excludableField(e, field)
		if value == "" {
			continue
		}
		for _, v := range strings.Split(list, ",") {
			if v = strings.TrimSpace(v); v != "" && strings.EqualFold(v, value) {
				return false
			}
		}
	}
	return true
}

// excludableField resolves the fields an Exclude filter may name. Unknown
// fields return "" and are ignored (they can't be honoured, and inventing a
// match would drop rows the caller never asked to exclude).
func excludableField(e *chunk.Entry, field string) string {
	if v := dictColumnValue(e, field); v != "" {
		return v
	}
	v, _ := scanColumnValue(e, field)
	return v
}

// forEachWALEntry calls fn for every entry in every given WAL file. fn returns
// false to stop the scan early. Entries are either shared with other in-flight
// scans (cached) or reused across records (streamed), so fn must neither modify
// nor retain them.
func forEachWALEntry(c *walCache, paths []walSource, fn func(e *chunk.Entry) bool) {
	stopped := false
	for _, src := range paths {
		c.forEach(src, func(e *chunk.Entry) bool {
			stopped = !fn(e)
			return !stopped
		})
		if stopped {
			return
		}
	}
}
