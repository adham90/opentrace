package opentrace

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	maxSendAttempts  = 3
	retryBaseDelay   = 250 * time.Millisecond
	gzipMinBodyBytes = 1024
	userAgent        = "opentrace-go/0.1"
)

// entry is one row of the /api/v2/logs wire format (GET /spec on the server
// documents every field).
type entry struct {
	Ts           string                     `json:"ts"`
	Level        string                     `json:"level"`
	Service      string                     `json:"service"`
	Message      string                     `json:"message"`
	Env          string                     `json:"env,omitempty"`
	Version      string                     `json:"version,omitempty"`
	Host         string                     `json:"host,omitempty"`
	Kind         string                     `json:"kind,omitempty"`
	EventType    string                     `json:"event_type,omitempty"`
	TraceID      string                     `json:"trace_id,omitempty"`
	SpanID       string                     `json:"span_id,omitempty"`
	ParentSpanID string                     `json:"parent_span_id,omitempty"`
	RequestID    string                     `json:"request_id,omitempty"`
	UserID       string                     `json:"user_id,omitempty"`
	TenantID     string                     `json:"tenant_id,omitempty"`
	SessionID    string                     `json:"session_id,omitempty"`
	Method       string                     `json:"method,omitempty"`
	Path         string                     `json:"path,omitempty"`
	Route        string                     `json:"route,omitempty"`
	Status       int                        `json:"status,omitempty"`
	DurationMs   float64                    `json:"duration_ms,omitempty"`
	DbMs         float64                    `json:"db_ms,omitempty"`
	DbCount      int                        `json:"db_count,omitempty"`
	ExtMs        float64                    `json:"ext_ms,omitempty"`
	ExtCount     int                        `json:"ext_count,omitempty"`
	NPlusOne     bool                       `json:"n_plus_one,omitempty"`
	DupQueries   int                        `json:"dup_queries,omitempty"`
	JobClass     string                     `json:"job_class,omitempty"`
	JobID        string                     `json:"job_id,omitempty"`
	ErrorClass   string                     `json:"error_class,omitempty"`
	ErrorMessage string                     `json:"error_message,omitempty"`
	SourceFile   string                     `json:"source_file,omitempty"`
	SourceLine   int                        `json:"source_line,omitempty"`
	Body         map[string]json.RawMessage `json:"body,omitempty"`
}

func (c *Client) loop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.cfg.FlushInterval)
	defer ticker.Stop()
	batch := make([]entry, 0, c.cfg.BatchSize)

	send := func() {
		for len(batch) > 0 {
			n := min(len(batch), c.cfg.BatchSize)
			c.send(batch[:n])
			batch = batch[n:]
		}
		batch = make([]entry, 0, c.cfg.BatchSize)
	}
	drain := func() {
		for {
			select {
			case e := <-c.ch:
				batch = append(batch, e)
			default:
				return
			}
		}
	}

	for {
		select {
		case e := <-c.ch:
			batch = append(batch, e)
			if len(batch) >= c.cfg.BatchSize {
				send()
			}
		case <-ticker.C:
			send()
		case ack := <-c.flushReq:
			drain()
			send()
			close(ack)
		case <-c.done:
			drain()
			send()
			return
		}
	}
}

// send posts one batch, retrying transient failures. The batch id stays the
// same across retries so the server can drop a duplicate delivery.
func (c *Client) send(batch []entry) {
	body, gzipped, err := encodeBatch(batch)
	if err != nil {
		c.dropped.Add(int64(len(batch)))
		c.reportError(fmt.Errorf("encoding batch: %w", err))
		return
	}
	batchID := newUUID()

	for attempt := 0; attempt < maxSendAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(retryBaseDelay << (attempt - 1)):
			case <-c.done:
			}
		}
		retry, err := c.post(body, gzipped, batchID)
		if err == nil {
			c.sent.Add(int64(len(batch)))
			return
		}
		if !retry || attempt == maxSendAttempts-1 {
			c.dropped.Add(int64(len(batch)))
			c.reportError(err)
			return
		}
	}
}

func (c *Client) post(body []byte, gzipped bool, batchID string) (retry bool, err error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Batch-ID", batchID)
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return true, fmt.Errorf("sending batch: %w", err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 300 {
		return false, nil
	}
	err = fmt.Errorf("server returned %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return retry, err
}

func encodeBatch(batch []entry) ([]byte, bool, error) {
	raw, err := json.Marshal(batch)
	if err != nil {
		return nil, false, err
	}
	if len(raw) < gzipMinBodyBytes {
		return raw, false, nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, false, err
	}
	if err := zw.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
