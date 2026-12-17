package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Set these to run the integration test against an already-running
// S3-compatible server instead of starting one in Docker.
const (
	envTestS3Endpoint = "OPENTRACE_TEST_S3_ENDPOINT"
	envTestS3Key      = "OPENTRACE_TEST_S3_ACCESS_KEY_ID"
	envTestS3Secret   = "OPENTRACE_TEST_S3_SECRET_ACCESS_KEY"
)

// The Docker server is Versity Gateway: a small (~37 MB) S3 server that
// enforces SigV4 and serves the bucket and object calls the client makes.
// MinIO stopped publishing images to Docker Hub and quay.io, so it can no
// longer be pulled.
const (
	s3Image     = "versity/versitygw:v1.12.0"
	s3Port      = "7070/tcp"
	s3User      = "opentrace"
	s3Password  = "opentrace-secret"
	s3Health    = "/health"
	s3DataDir   = "/tmp/vgw"
	s3StartWait = 60 * time.Second
)

// startS3Server returns a client for a fresh bucket on a real S3 implementation:
// the server named by OPENTRACE_TEST_S3_ENDPOINT, or a throwaway Versity
// Gateway container.
func startS3Server(t *testing.T) *s3.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping S3 integration test in -short mode")
	}
	ctx := context.Background()
	if endpoint := os.Getenv(envTestS3Endpoint); endpoint != "" {
		return newIntegrationClient(t, endpoint, os.Getenv(envTestS3Key), os.Getenv(envTestS3Secret))
	}
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        s3Image,
			Cmd:          []string{"--health", s3Health, "posix", s3DataDir},
			Env:          map[string]string{"ROOT_ACCESS_KEY_ID": s3User, "ROOT_SECRET_ACCESS_KEY": s3Password},
			ExposedPorts: []string{s3Port},
			WaitingFor:   wait.ForHTTP(s3Health).WithPort(s3Port).WithStartupTimeout(s3StartWait),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("starting S3 server: %v", err)
	}
	t.Cleanup(func() { container.Terminate(context.Background()) })

	endpoint, err := container.PortEndpoint(ctx, s3Port, "http")
	if err != nil {
		t.Fatal(err)
	}
	return newIntegrationClient(t, endpoint, s3User, s3Password)
}

func newIntegrationClient(t *testing.T, endpoint, key, secret string) *s3.Client {
	t.Helper()
	c, err := s3.New(s3.Config{
		Endpoint:  endpoint,
		Bucket:    fmt.Sprintf("opentrace-it-%d", time.Now().UnixNano()),
		PathStyle: true,
		Creds:     s3.Credentials{AccessKeyID: key, SecretAccessKey: secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CreateBucket(context.Background()); err != nil {
		t.Fatalf("creating bucket: %v", err)
	}
	return c
}

// TestMinIOBackupAndRestore runs the full backup → prune → restore cycle
// against a real S3 implementation, which checks the signer, paging and
// error handling against something other than our own fake.
func TestMinIOBackupAndRestore(t *testing.T) {
	client := startS3Server(t)
	env := newTestEnv(t)
	env.client = client
	ctx := context.Background()

	var names []string
	for i := 1; i <= 3; i++ {
		names = append(names, writeSegment(t, env.logsDir, env.now.Add(-time.Duration(i)*time.Hour), true))
	}
	expired := env.now.Add(-30 * 24 * time.Hour).Format(segmentDirLayout)
	if err := client.PutBytes(ctx, testPrefix+logsPrefix+expired+"/"+sealMarker, []byte("ok")); err != nil {
		t.Fatalf("seeding expired segment: %v", err)
	}

	env.backupper(7*24*time.Hour, 0).RunOnce(ctx)

	remote, err := listRemoteSegments(ctx, client, testPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := remote[expired]; ok {
		t.Error("expired segment survived prune")
	}
	for _, n := range names {
		if seg := remote[n]; seg == nil || !seg.complete || len(seg.keys) != 4 {
			t.Errorf("segment %s in bucket = %+v", n, seg)
		}
	}

	target := t.TempDir()
	report, err := Restore(ctx, RestoreOptions{
		Client: client, Prefix: testPrefix,
		LogsDir: filepath.Join(target, "logs"), DBPath: filepath.Join(target, "opentrace.db"),
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if report.SegmentsRestored != len(names) {
		t.Errorf("restored %d segments, want %d", report.SegmentsRestored, len(names))
	}
	if got := readNote(t, filepath.Join(target, "opentrace.db")); got != "original" {
		t.Errorf("restored note = %q", got)
	}
	if _, err := client.Head(ctx, "does/not/exist"); !errors.Is(err, s3.ErrNotFound) {
		t.Errorf("HEAD of a missing key in %s: err = %v, want ErrNotFound", client.Bucket(), err)
	}
}
