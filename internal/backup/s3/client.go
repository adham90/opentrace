// Package s3 is a minimal client for S3-compatible object stores (AWS S3,
// Cloudflare R2, Backblaze B2, Hetzner Object Storage, MinIO) built on the
// standard library. It implements only what off-box backups need: single-part
// PUT, GET, HEAD, DELETE and ListObjectsV2, all signed with Signature V4.
package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// serviceName is the SigV4 service for every S3-compatible API.
	serviceName = "s3"
	// defaultRegion is used when none is configured; MinIO and most
	// S3-compatible stores accept it, and R2 also accepts "auto".
	defaultRegion = "us-east-1"
	// MaxSinglePutBytes is S3's limit for a single-part upload. Segments and
	// SQLite snapshots are far below it; anything larger is refused rather
	// than sent and rejected after the transfer.
	MaxSinglePutBytes = 5 << 30
	// listPageSize is the ListObjectsV2 page size (the API maximum).
	listPageSize = 1000
	// maxErrorBodyBytes caps how much of an error response is read.
	maxErrorBodyBytes = 4 << 10
	// maxAttempts bounds retries of transient failures (network, 5xx, 429).
	maxAttempts = 4
	// retryBaseDelay is the first backoff delay; it doubles per attempt.
	retryBaseDelay = 500 * time.Millisecond
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("s3: object not found")

// Config describes how to reach a bucket.
type Config struct {
	// Endpoint is the service base URL, e.g. https://<account>.r2.cloudflarestorage.com.
	// Empty means AWS S3 for Region.
	Endpoint string
	Region   string
	Bucket   string
	Creds    Credentials
	// PathStyle addresses the bucket as /<bucket>/<key> instead of as a
	// <bucket>.<host> subdomain. Required by MinIO; accepted by R2, B2 and Hetzner.
	PathStyle bool
	// HTTPClient overrides the transport (tests); nil uses a default client.
	HTTPClient *http.Client
}

// Client talks to one bucket.
type Client struct {
	base      *url.URL
	bucket    string
	region    string
	creds     Credentials
	pathStyle bool
	http      *http.Client
	now       func() time.Time
}

// Object is one entry from a listing.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// New validates cfg and returns a client.
func New(cfg Config) (*Client, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket is required")
	}
	if cfg.Creds.AccessKeyID == "" || cfg.Creds.SecretAccessKey == "" {
		return nil, errors.New("s3: access key id and secret access key are required")
	}
	region := cfg.Region
	if region == "" {
		region = defaultRegion
	}
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	base, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("s3: invalid endpoint %q", cfg.Endpoint)
	}
	if base.Scheme != "https" && base.Scheme != "http" {
		return nil, fmt.Errorf("s3: endpoint scheme must be http or https, got %q", base.Scheme)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &Client{
		base:      base,
		bucket:    cfg.Bucket,
		region:    region,
		creds:     cfg.Creds,
		pathStyle: cfg.PathStyle,
		http:      hc,
		now:       time.Now,
	}, nil
}

// Bucket returns the bucket name.
func (c *Client) Bucket() string { return c.bucket }

// objectURL builds the request URL for key ("" addresses the bucket itself).
func (c *Client) objectURL(key string, query url.Values) *url.URL {
	u := *c.base
	basePath := strings.TrimRight(u.Path, "/")
	switch {
	case c.pathStyle && key == "":
		u.Path = basePath + "/" + c.bucket
	case c.pathStyle:
		u.Path = basePath + "/" + c.bucket + "/" + key
	default:
		u.Host = c.bucket + "." + u.Host
		u.Path = basePath + "/" + key
	}
	// Send exactly the encoding that was signed, so a key character Go would
	// leave unescaped on the wire cannot produce a signature mismatch.
	u.RawPath = canonicalURI(&u)
	u.RawQuery = query.Encode()
	return &u
}

// request is one signed call; body is re-opened per attempt so retries can
// resend it.
type request struct {
	method      string
	key         string
	query       url.Values
	body        func() (io.ReadCloser, error)
	size        int64
	payloadHash string
	headers     map[string]string
}

// do sends r with retries for transient failures and returns a 2xx response.
// The caller closes the body.
func (c *Client) do(ctx context.Context, r request) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay << (attempt - 1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		resp, err := c.doOnce(ctx, r)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable(err) || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) doOnce(ctx context.Context, r request) (*http.Response, error) {
	var body io.ReadCloser
	if r.body != nil {
		b, err := r.body()
		if err != nil {
			return nil, err
		}
		body = b
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.objectURL(r.key, r.query).String(), body)
	if err != nil {
		if body != nil {
			body.Close()
		}
		return nil, fmt.Errorf("s3: building request: %w", err)
	}
	if body != nil {
		req.ContentLength = r.size
	}
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	hash := r.payloadHash
	if hash == "" {
		hash = emptyPayloadHash
	}
	req.Header.Set("X-Amz-Content-Sha256", hash)
	signV4(req, hash, c.creds, c.region, serviceName, c.now())

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &transientError{err: fmt.Errorf("s3: %s %s: %w", r.method, r.key, err)}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	return nil, responseError(r, resp)
}

// StatusError is a non-2xx answer from the store.
type StatusError struct {
	Method     string
	Key        string
	StatusCode int
	Code       string
	Message    string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("s3: %s %q: HTTP %d", e.Method, e.Key, e.StatusCode)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// transientError marks network failures, which are always worth retrying.
type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func retryable(err error) bool {
	var te *transientError
	if errors.As(err, &te) {
		return true
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests
	}
	return false
}

func responseError(r request, resp *http.Response) error {
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrNotFound, r.key)
	}
	se := &StatusError{Method: r.method, Key: r.key, StatusCode: resp.StatusCode}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	var x struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(data, &x) == nil {
		se.Code, se.Message = x.Code, x.Message
	}
	return se
}

// PutBytes uploads data to key.
func (c *Client) PutBytes(ctx context.Context, key string, data []byte) error {
	sum := sha256.Sum256(data)
	resp, err := c.do(ctx, request{
		method:      http.MethodPut,
		key:         key,
		body:        func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil },
		size:        int64(len(data)),
		payloadHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return err
	}
	drainClose(resp)
	return nil
}

// PutFile streams the file at path to key. The payload is hashed in a first
// pass so the upload is fully signed without holding the file in memory.
func (c *Client) PutFile(ctx context.Context, key, path string) error {
	size, hash, err := hashFile(path)
	if err != nil {
		return err
	}
	if size > MaxSinglePutBytes {
		return fmt.Errorf("s3: %s is %d bytes, above the %d byte single-upload limit", path, size, int64(MaxSinglePutBytes))
	}
	resp, err := c.do(ctx, request{
		method:      http.MethodPut,
		key:         key,
		body:        func() (io.ReadCloser, error) { return os.Open(path) },
		size:        size,
		payloadHash: hash,
	})
	if err != nil {
		return err
	}
	drainClose(resp)
	return nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// Get streams the object at key into w.
func (c *Client) Get(ctx context.Context, key string, w io.Writer) error {
	resp, err := c.do(ctx, request{method: http.MethodGet, key: key})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("s3: reading %q: %w", key, err)
	}
	return nil
}

// Head returns the object's size and modification time, or ErrNotFound.
func (c *Client) Head(ctx context.Context, key string) (Object, error) {
	resp, err := c.do(ctx, request{method: http.MethodHead, key: key})
	if err != nil {
		return Object{}, err
	}
	drainClose(resp)
	obj := Object{Key: key, Size: resp.ContentLength}
	if lm, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		obj.LastModified = lm
	}
	return obj, nil
}

// Delete removes key. Deleting a missing key is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, request{method: http.MethodDelete, key: key})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	drainClose(resp)
	return nil
}

// CreateBucket creates the configured bucket. An already-owned bucket is not
// an error. Most providers expect buckets to be created in their console; this
// exists for self-hosted stores such as MinIO.
func (c *Client) CreateBucket(ctx context.Context) error {
	resp, err := c.do(ctx, request{method: http.MethodPut})
	var se *StatusError
	if errors.As(err, &se) && se.Code == "BucketAlreadyOwnedByYou" {
		return nil
	}
	if err != nil {
		return err
	}
	drainClose(resp)
	return nil
}

// listResult is the subset of a ListObjectsV2 response the client reads.
type listResult struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// List calls fn for every object whose key starts with prefix, paging through
// ListObjectsV2. Returning an error from fn stops the listing.
func (c *Client) List(ctx context.Context, prefix string, fn func(Object) error) error {
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("max-keys", strconv.Itoa(listPageSize))
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		page, err := c.listPage(ctx, q)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			obj := Object{Key: o.Key, Size: o.Size}
			if t, err := time.Parse(time.RFC3339, o.LastModified); err == nil {
				obj.LastModified = t
			}
			if err := fn(obj); err != nil {
				return err
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return nil
		}
		token = page.NextContinuationToken
	}
}

func (c *Client) listPage(ctx context.Context, q url.Values) (*listResult, error) {
	resp, err := c.do(ctx, request{method: http.MethodGet, query: q})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var page listResult
	if err := xml.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, fmt.Errorf("s3: decoding listing: %w", err)
	}
	return &page, nil
}

func drainClose(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
	resp.Body.Close()
}
