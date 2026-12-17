package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3/s3test"
)

var testCreds = Credentials{AccessKeyID: "test-key", SecretAccessKey: "test-secret"}

// verifySignature recomputes the request's SigV4 signature from the headers
// it claims to have signed, so the fake rejects anything the client signed
// differently from what it sent.
func verifySignature(r *http.Request) error {
	auth := r.Header.Get("Authorization")
	_, after, ok := strings.Cut(auth, "SignedHeaders=")
	if !ok {
		return errors.New("no SignedHeaders")
	}
	signed, sig, ok := strings.Cut(after, ", Signature=")
	if !ok {
		return errors.New("no Signature")
	}
	at, err := time.Parse(amzDateFormat, r.Header.Get("X-Amz-Date"))
	if err != nil {
		return err
	}
	clone, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	clone.Host = r.Host
	for _, h := range strings.Split(signed, ";") {
		if h != "host" {
			clone.Header.Set(h, r.Header.Get(h))
		}
	}
	signV4(clone, r.Header.Get("X-Amz-Content-Sha256"), testCreds, "us-east-1", serviceName, at)
	if !strings.HasSuffix(clone.Header.Get("Authorization"), "Signature="+sig) {
		return errors.New("signature mismatch")
	}
	return nil
}

func newTestClient(t *testing.T) (*Client, *s3test.Server) {
	t.Helper()
	fake := s3test.New("backups")
	fake.Verify = verifySignature
	t.Cleanup(fake.Close)
	c, err := New(Config{Endpoint: fake.URL, Bucket: "backups", Creds: testCreds, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake
}

func TestClientPutGetHeadDelete(t *testing.T) {
	c, fake := newTestClient(t)
	ctx := context.Background()

	if err := c.PutBytes(ctx, "a/b c+d.txt", []byte("hello")); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	if got, _ := fake.Object("a/b c+d.txt"); string(got) != "hello" {
		t.Fatalf("stored %q", got)
	}

	path := filepath.Join(t.TempDir(), "seg.col")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 70_000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.PutFile(ctx, "logs/seg.col", path); err != nil {
		t.Fatalf("PutFile: %v", err)
	}

	var buf bytes.Buffer
	if err := c.Get(ctx, "logs/seg.col", &buf); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if buf.Len() != 70_000 {
		t.Fatalf("Get returned %d bytes", buf.Len())
	}

	obj, err := c.Head(ctx, "logs/seg.col")
	if err != nil || obj.Size != 70_000 {
		t.Fatalf("Head = %+v, %v", obj, err)
	}
	if _, err := c.Head(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head(missing) err = %v, want ErrNotFound", err)
	}
	if err := c.Get(ctx, "missing", &buf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
	}

	if err := c.Delete(ctx, "logs/seg.col"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := c.Delete(ctx, "logs/seg.col"); err != nil {
		t.Fatalf("Delete of a missing key should succeed: %v", err)
	}
	if _, ok := fake.Object("logs/seg.col"); ok {
		t.Fatal("object still present after Delete")
	}
}

func TestClientListPages(t *testing.T) {
	c, fake := newTestClient(t)
	fake.PageSize = 3
	for i := 0; i < 8; i++ {
		fake.PutObject(fmt.Sprintf("logs/%02d", i), []byte("x"))
	}
	fake.PutObject("db/snap", []byte("x"))

	var keys []string
	err := c.List(context.Background(), "logs/", func(o Object) error {
		keys = append(keys, o.Key)
		return nil
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(keys) != 8 || keys[0] != "logs/00" || keys[7] != "logs/07" {
		t.Fatalf("List = %v", keys)
	}
	if fake.Requests(http.MethodGet) < 3 {
		t.Fatalf("expected paging across several requests, got %d", fake.Requests(http.MethodGet))
	}
}

func TestClientRetriesTransientFailures(t *testing.T) {
	c, fake := newTestClient(t)
	fake.FailNext = 2
	if err := c.PutBytes(context.Background(), "k", []byte("v")); err != nil {
		t.Fatalf("PutBytes after two 503s: %v", err)
	}
	if fake.Requests(http.MethodPut) != 3 {
		t.Fatalf("PUT attempts = %d, want 3", fake.Requests(http.MethodPut))
	}
}

func TestClientRejectsBadSignature(t *testing.T) {
	fake := s3test.New("backups")
	fake.Verify = verifySignature
	defer fake.Close()
	c, err := New(Config{Endpoint: fake.URL, Bucket: "backups", PathStyle: true,
		Creds: Credentials{AccessKeyID: "test-key", SecretAccessKey: "wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	err = c.PutBytes(context.Background(), "k", []byte("v"))
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusForbidden || se.Code != "SignatureDoesNotMatch" {
		t.Fatalf("err = %v, want 403 SignatureDoesNotMatch", err)
	}
	if fake.Requests(http.MethodPut) != 1 {
		t.Fatalf("a 403 must not be retried; attempts = %d", fake.Requests(http.MethodPut))
	}
}

func TestObjectURL(t *testing.T) {
	aws, err := New(Config{Region: "eu-west-1", Bucket: "b", Creds: testCreds})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.objectURL("logs/x", nil).String(); got != "https://b.s3.eu-west-1.amazonaws.com/logs/x" {
		t.Errorf("virtual-hosted URL = %s", got)
	}
	minio, err := New(Config{Endpoint: "http://localhost:9000/", Bucket: "b", Creds: testCreds, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := minio.objectURL("logs/a b", nil).String(); got != "http://localhost:9000/b/logs/a%20b" {
		t.Errorf("path-style URL = %s", got)
	}
	r2, err := New(Config{Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Bucket: "b", Creds: testCreds, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := r2.objectURL("", nil).String(); got != "https://acct.r2.cloudflarestorage.com/b" {
		t.Errorf("bucket URL = %s", got)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{Creds: testCreds}); err == nil {
		t.Error("missing bucket accepted")
	}
	if _, err := New(Config{Bucket: "b"}); err == nil {
		t.Error("missing credentials accepted")
	}
	if _, err := New(Config{Bucket: "b", Creds: testCreds, Endpoint: "ftp://x"}); err == nil {
		t.Error("non-http endpoint accepted")
	}
}
