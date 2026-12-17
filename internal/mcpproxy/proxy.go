// Package mcpproxy bridges an MCP client speaking stdio to a running
// OpenTrace server's Streamable HTTP endpoint. `opentrace mcp` uses it when
// OPENTRACE_URL is set, so an agent on a laptop talks to the shared server
// instead of opening a second copy of the data directory.
//
// The bridge is deliberately small: every newline-delimited JSON-RPC message
// read from stdin is POSTed to /mcp, and every message in the reply — plain
// JSON or an SSE stream — is written to stdout. The server is stateless, so
// no session has to be kept alive; the proxy only replays the session id and
// protocol version from initialize as the transport spec asks.
package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// maxInFlight bounds concurrent requests to the server.
	maxInFlight = 8
	// requestTimeout bounds one request, including a streamed tool result.
	requestTimeout = 5 * time.Minute
	// maxMessageBytes bounds one stdin message and one SSE event.
	maxMessageBytes = 16 << 20
	// maxErrorBody is how much of a failed HTTP reply is quoted to the client.
	maxErrorBody = 512
	// proxyErrorCode is the JSON-RPC error code for transport failures
	// (implementation-defined server error range).
	proxyErrorCode = -32000
	// methodInitialize is the MCP handshake request.
	methodInitialize = "initialize"
)

// Config configures the bridge.
type Config struct {
	// Endpoint is the server's MCP URL, e.g. https://trace.example.com/mcp.
	Endpoint string
	// Token is the user's MCP token, sent as a bearer token.
	Token string
	// HTTPClient defaults to http.DefaultClient.
	HTTPClient *http.Client
}

// EndpointFor turns a server base URL into its MCP endpoint. A URL that
// already ends in /mcp is used as is.
func EndpointFor(serverURL string) string {
	u := strings.TrimRight(serverURL, "/")
	if strings.HasSuffix(u, "/mcp") {
		return u
	}
	return u + "/mcp"
}

// proxy holds the bridge state shared by in-flight requests.
type proxy struct {
	cfg    Config
	client *http.Client

	outMu sync.Mutex
	out   io.Writer

	mu              sync.Mutex
	sessionID       string
	protocolVersion string
}

// envelope is the part of a JSON-RPC message the proxy routes on.
type envelope struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
}

// Run bridges in (MCP stdio from the client) to cfg.Endpoint and writes the
// server's messages to out. It returns when in is exhausted and every
// in-flight request has finished, or when ctx is cancelled.
func Run(ctx context.Context, cfg Config, in io.Reader, out io.Writer) error {
	if cfg.Endpoint == "" || cfg.Token == "" {
		return errors.New("mcpproxy: endpoint and token are required")
	}
	p := &proxy{cfg: cfg, client: cfg.HTTPClient, out: out}
	if p.client == nil {
		p.client = http.DefaultClient
	}

	reader := bufio.NewReaderSize(in, 64<<10)
	sem := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		line, err := readMessage(reader)
		if len(line) > 0 {
			var env envelope
			_ = json.Unmarshal(line, &env)
			if env.Method == methodInitialize {
				// Synchronous: later requests need its session id and version.
				p.forward(ctx, line, env)
			} else {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return ctx.Err()
				}
				wg.Add(1)
				go func(msg []byte, env envelope) {
					defer wg.Done()
					defer func() { <-sem }()
					p.forward(ctx, msg, env)
				}(line, env)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mcpproxy: reading stdin: %w", err)
		}
	}
}

// readMessage reads one newline-delimited message, trimmed. An empty result
// with a nil error is a blank line.
func readMessage(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		buf = append(buf, chunk...)
		if len(buf) > maxMessageBytes {
			return nil, fmt.Errorf("message exceeds %d bytes", maxMessageBytes)
		}
		if err != nil || !isPrefix {
			return bytes.TrimSpace(buf), err
		}
	}
}

// forward sends one client message to the server and relays the reply.
func (p *proxy) forward(ctx context.Context, msg []byte, env envelope) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.cfg.Endpoint, bytes.NewReader(msg))
	if err != nil {
		p.replyError(env, fmt.Sprintf("building request: %v", err))
		return
	}
	p.setHeaders(req)

	resp, err := p.client.Do(req)
	if err != nil {
		p.replyError(env, fmt.Sprintf("OpenTrace server unreachable at %s: %v", p.cfg.Endpoint, err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		p.replyError(env, fmt.Sprintf("OpenTrace server returned HTTP %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body))))
		return
	}
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		p.mu.Lock()
		p.sessionID = id
		p.mu.Unlock()
	}

	contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	switch strings.TrimSpace(contentType) {
	case "text/event-stream":
		err = readSSE(resp.Body, func(data []byte) { p.relay(data, env) })
	case "application/json":
		var body []byte
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxMessageBytes))
		if len(bytes.TrimSpace(body)) > 0 {
			p.relay(body, env)
		}
	}
	if err != nil {
		slog.Warn("mcpproxy: reading server reply failed", "method", env.Method, "error", err)
	}
}

// setHeaders adds the transport headers every POST carries.
func (p *proxy) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", p.sessionID)
	}
	if p.protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", p.protocolVersion)
	}
}

// relay writes one server message to the client, remembering the protocol
// version when it answers initialize.
func (p *proxy) relay(data []byte, req envelope) {
	if req.Method == methodInitialize {
		var reply struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if json.Unmarshal(data, &reply) == nil && reply.Result.ProtocolVersion != "" {
			p.mu.Lock()
			p.protocolVersion = reply.Result.ProtocolVersion
			p.mu.Unlock()
		}
	}
	p.write(data)
}

// replyError answers a request the server could not handle with a JSON-RPC
// error, so the client fails fast instead of waiting forever. Notifications
// have no id and get no reply.
func (p *proxy) replyError(req envelope, message string) {
	slog.Warn("mcpproxy: request failed", "method", req.Method, "error", message)
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return
	}
	msg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"error":   map[string]any{"code": proxyErrorCode, "message": message},
	})
	if err == nil {
		p.write(msg)
	}
}

// write emits one message as a single stdout line.
func (p *proxy) write(data []byte) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		slog.Warn("mcpproxy: dropping malformed server message", "error", err)
		return
	}
	buf.WriteByte('\n')
	p.outMu.Lock()
	defer p.outMu.Unlock()
	if _, err := p.out.Write(buf.Bytes()); err != nil {
		slog.Warn("mcpproxy: writing to stdout failed", "error", err)
	}
}

// readSSE calls emit with the data of every event in an SSE stream.
func readSSE(body io.Reader, emit func([]byte)) error {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64<<10), maxMessageBytes)
	var data []byte
	flush := func() {
		if len(bytes.TrimSpace(data)) > 0 {
			emit(data)
		}
		data = nil
	}
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case len(line) == 0:
			flush()
		case bytes.HasPrefix(line, []byte("data:")):
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" "))...)
		}
	}
	flush()
	return sc.Err()
}
