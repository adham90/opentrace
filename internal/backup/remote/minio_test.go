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
// S3-compatible server instead of starting MinIO in Docker.
const (
	envTestS3Endpoint = "OPENTRACE_TEST_S3_ENDPOINT"
	envTestS3Key      = "OPENTRACE_TEST_S3_ACCESS_KEY_ID"
	envTestS3Secret   = "OPENTRACE_TEST_S3_SECRET_ACCESS_KEY"
)

const (
	minioImage     = "minio/minio:latest"
	minioUser      = "opentrace"
	minioPassword  = "opentrace-secret"
	minioStartWait = 60 * time.Second
)

// startMinIO returns a client for a fresh bucket on a real S3 implementation:
// the server named by OPENTRACE_TEST_S3_ENDPOINT, or a throwaway MinIO
// container.
func startMinIO(t *testing.T) *s3.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping MinIO integration test in -short mode")
	}
	ctx := context.Background()
	if endpoint := os.Getenv(envTestS3Endpoint); endpoint != "" {
		return newIntegrationClient(t, endpoint, os.Getenv(envTestS3Key), os.Getenv(envTestS3Secret))
	}
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        minioImage,
			Cmd:          []string{"server", "/data"},
			Env:          map[string]string{"MINIO_ROOT_USER": minioUser, "MINIO_ROOT_PASSWORD": minioPassword},
			ExposedPorts: []string{"9000/tcp"},
			WaitingFor:   wait.ForHTTP("/minio/health/live").WithPort("9000/tcp").WithStartupTimeout(minioStartWait),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("starting MinIO: %v", err)
	}
	t.Cleanup(func() { container.Terminate(context.Background()) })

	endpoint, err := container.PortEndpoint(ctx, "9000/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	return newIntegrationClient(t, endpoint, minioUser, minioPassword)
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
	client := startMinIO(t)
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
