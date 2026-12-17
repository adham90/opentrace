// Package s3test provides an in-memory S3-compatible server for tests.
package s3test

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultPageSize mirrors the real ListObjectsV2 maximum.
const defaultPageSize = 1000

// Server is a path-style, single-bucket fake of the S3 object API: PUT, GET,
// HEAD, DELETE and ListObjectsV2 with continuation tokens.
type Server struct {
	*httptest.Server

	// Bucket is the only bucket the fake answers for.
	Bucket string
	// PageSize caps keys per listing page (0 = 1000), so tests can force paging.
	PageSize int
	// Verify, when set, checks each request (e.g. its signature) before it is
	// served; a non-nil error answers 403.
	Verify func(*http.Request) error
	// FailNext makes the next N requests answer 503, to exercise retries.
	FailNext int

	mu       sync.Mutex
	objects  map[string][]byte
	modified map[string]time.Time
	requests map[string]int
}

// New starts a fake for bucket.
func New(bucket string) *Server {
	s := &Server{
		Bucket:   bucket,
		objects:  map[string][]byte{},
		modified: map[string]time.Time{},
		requests: map[string]int{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Keys returns every stored key, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Object returns a stored object's bytes.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return b, ok
}

// PutObject stores an object directly, bypassing HTTP.
func (s *Server) PutObject(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = data
	s.modified[key] = time.Now().UTC()
}

// Requests returns how many requests used method (e.g. "PUT").
func (s *Server) Requests(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[method]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests[r.Method]++
	fail := s.FailNext > 0
	if fail {
		s.FailNext--
	}
	s.mu.Unlock()
	if fail {
		writeError(w, http.StatusServiceUnavailable, "SlowDown")
		return
	}
	if s.Verify != nil {
		if err := s.Verify(r); err != nil {
			writeError(w, http.StatusForbidden, "SignatureDoesNotMatch")
			return
		}
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != s.Bucket {
		writeError(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" && r.Method == http.MethodGet {
		s.list(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		s.PutObject(key, data)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		s.get(w, r, key)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, key)
		delete(s.modified, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	data, ok := s.objects[key]
	mod := s.modified[key]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Last-Modified", mod.Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write(data)
	}
}

type listEntry struct {
	Key          string `xml:"Key"`
	Size         int    `xml:"Size"`
	LastModified string `xml:"LastModified"`
}

type listResponse struct {
	XMLName               xml.Name    `xml:"ListBucketResult"`
	Contents              []listEntry `xml:"Contents"`
	IsTruncated           bool        `xml:"IsTruncated"`
	NextContinuationToken string      `xml:"NextContinuationToken,omitempty"`
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	start := q.Get("continuation-token")
	pageSize := s.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n > 0 && n < pageSize {
		pageSize = n
	}

	var resp listResponse
	for _, k := range s.Keys() {
		if !strings.HasPrefix(k, prefix) || k <= start {
			continue
		}
		if len(resp.Contents) == pageSize {
			resp.IsTruncated = true
			resp.NextContinuationToken = resp.Contents[len(resp.Contents)-1].Key
			break
		}
		s.mu.Lock()
		resp.Contents = append(resp.Contents, listEntry{
			Key:          k,
			Size:         len(s.objects[k]),
			LastModified: s.modified[k].Format(time.RFC3339),
		})
		s.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/xml")
	xml.NewEncoder(w).Encode(resp)
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	xml.NewEncoder(w).Encode(struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
	}{Code: code})
}
