package remote

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/adham90/opentrace/internal/backup/s3/s3test"
	logadapter "github.com/adham90/opentrace/internal/logstore/adapter"
	"github.com/adham90/opentrace/internal/logstore/engine"
	logsingest "github.com/adham90/opentrace/internal/logstore/ingest"
	"github.com/adham90/opentrace/pkg/store"

	_ "modernc.org/sqlite"
)

const testPrefix = "prod/"

func newFakeBucket(t *testing.T) (*s3.Client, *s3test.Server) {
	t.Helper()
	fake := s3test.New("bk")
	t.Cleanup(fake.Close)
	c, err := s3.New(s3.Config{
		Endpoint:  fake.URL,
		Bucket:    "bk",
		PathStyle: true,
		Creds:     s3.Credentials{AccessKeyID: "id", SecretAccessKey: "secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, fake
}

// writeDB creates a SQLite database shaped enough for backup verification.
func writeDB(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"PRAGMA journal_mode=WAL",
		"CREATE TABLE IF NOT EXISTS schema_version (version INTEGER)",
		"INSERT INTO schema_version VALUES (1)",
		"CREATE TABLE IF NOT EXISTS notes (body TEXT)",
		"DELETE FROM notes",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := db.Exec("INSERT INTO notes VALUES (?)", marker); err != nil {
		t.Fatal(err)
	}
}

func readNote(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var body string
	if err := db.QueryRow("SELECT body FROM notes").Scan(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

// writeSegment fakes a sealed (or, without the marker, unsealed) segment dir.
func writeSegment(t *testing.T, logsDir string, hour time.Time, sealed bool) string {
	t.Helper()
	name := hour.UTC().Format(segmentDirLayout)
	dir := filepath.Join(logsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"active.wal": "wal"}
	if sealed {
		files = map[string]string{
			"chunk_000.col": "columns-" + name,
			"chunk_000.idx": "index-" + name,
			"meta.json":     "{}",
			sealMarker:      "ok",
		}
	}
	for f, body := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return name
}

type testEnv struct {
	dataDir string
	logsDir string
	dbPath  string
	client  *s3.Client
	fake    *s3test.Server
	now     time.Time
}

func newTestEnv(t *testing.T) *testEnv {
	dataDir := t.TempDir()
	env := &testEnv{
		dataDir: dataDir,
		logsDir: filepath.Join(dataDir, "logs"),
		dbPath:  filepath.Join(dataDir, "opentrace.db"),
		now:     time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC),
	}
	env.client, env.fake = newFakeBucket(t)
	writeDB(t, env.dbPath, "original")
	return env
}

func (e *testEnv) backupper(retention time.Duration, keep int) *Backupper {
	return New(Options{
		Client:        e.client,
		Prefix:        testPrefix,
		LogsDir:       e.logsDir,
		DBPath:        e.dbPath,
		KeepSnapshots: keep,
		Retention:     func(context.Context) (time.Duration, error) { return retention, nil },
		Now:           func() time.Time { return e.now },
	})
}

func TestRunOnceUploadsSealedSegmentsOnceAndSnapshots(t *testing.T) {
	env := newTestEnv(t)
	sealed := writeSegment(t, env.logsDir, env.now.Add(-2*time.Hour), true)
	live := writeSegment(t, env.logsDir, env.now, false)
	expired := writeSegment(t, env.logsDir, env.now.Add(-72*time.Hour), true)

	b := env.backupper(48*time.Hour, 0)
	b.RunOnce(context.Background())

	keys := env.fake.Keys()
	for _, f := range []string{"chunk_000.col", "chunk_000.idx", "meta.json", sealMarker} {
		if _, ok := env.fake.Object(testPrefix + logsPrefix + sealed + "/" + f); !ok {
			t.Errorf("missing %s/%s in bucket; keys=%v", sealed, f, keys)
		}
	}
	for _, k := range keys {
		if strings.Contains(k, live) {
			t.Errorf("unsealed segment uploaded: %s", k)
		}
		if strings.Contains(k, expired) {
			t.Errorf("segment past retention uploaded: %s", k)
		}
	}
	snaps, err := listSnapshots(context.Background(), env.client, testPrefix)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %v, %v; want 1", snaps, err)
	}

	// A second pass and a restarted backupper must not upload anything again:
	// segments are immutable, and the snapshot interval has not elapsed.
	puts := env.fake.Requests(http.MethodPut)
	b.RunOnce(context.Background())
	env.backupper(48*time.Hour, 0).RunOnce(context.Background())
	if got := env.fake.Requests(http.MethodPut); got != puts {
		t.Fatalf("re-uploaded: PUTs went from %d to %d", puts, got)
	}
}

func TestPartialRemoteSegmentIsReuploaded(t *testing.T) {
	env := newTestEnv(t)
	name := writeSegment(t, env.logsDir, env.now.Add(-time.Hour), true)
	// A previous run died after the chunk but before the marker.
	env.fake.PutObject(testPrefix+logsPrefix+name+"/chunk_000.col", []byte("partial"))

	env.backupper(0, 0).RunOnce(context.Background())

	if _, ok := env.fake.Object(testPrefix + logsPrefix + name + "/" + sealMarker); !ok {
		t.Fatal("incomplete remote segment was not re-uploaded")
	}
	got, _ := env.fake.Object(testPrefix + logsPrefix + name + "/chunk_000.col")
	if string(got) != "columns-"+name {
		t.Fatalf("chunk = %q, want the local bytes", got)
	}
}

func TestPruneRemoteHonoursRetention(t *testing.T) {
	env := newTestEnv(t)
	old := env.now.Add(-10 * 24 * time.Hour).Format(segmentDirLayout)
	recent := env.now.Add(-2 * time.Hour).Format(segmentDirLayout)
	for _, name := range []string{old, recent} {
		for _, f := range []string{"chunk_000.col", sealMarker} {
			env.fake.PutObject(testPrefix+logsPrefix+name+"/"+f, []byte("x"))
		}
	}

	env.backupper(7*24*time.Hour, 0).RunOnce(context.Background())

	for _, k := range env.fake.Keys() {
		if strings.Contains(k, old) {
			t.Errorf("expired segment still in bucket: %s", k)
		}
	}
	if _, ok := env.fake.Object(testPrefix + logsPrefix + recent + "/" + sealMarker); !ok {
		t.Error("segment inside retention was deleted")
	}

	// Retention 0 means keep forever: nothing is deleted.
	env.fake.PutObject(testPrefix+logsPrefix+old+"/"+sealMarker, []byte("x"))
	env.backupper(0, 0).RunOnce(context.Background())
	if _, ok := env.fake.Object(testPrefix + logsPrefix + old + "/" + sealMarker); !ok {
		t.Error("retention 0 deleted a remote segment")
	}
}

func TestSnapshotsAreScheduledAndTrimmed(t *testing.T) {
	env := newTestEnv(t)
	b := env.backupper(0, 2)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		b.RunOnce(ctx)
		env.now = env.now.Add(DefaultSnapshotInterval)
	}
	snaps, err := listSnapshots(ctx, env.client, testPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("kept %d snapshots, want 2", len(snaps))
	}
	want := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC).Add(3 * DefaultSnapshotInterval)
	if !snaps[1].takenAt.Equal(want) {
		t.Errorf("newest snapshot at %s, want %s", snaps[1].takenAt, want)
	}

	// Within the interval, no new snapshot is taken.
	env.now = snaps[1].takenAt.Add(time.Minute)
	puts := env.fake.Requests(http.MethodPut)
	b.RunOnce(ctx)
	if env.fake.Requests(http.MethodPut) != puts {
		t.Error("snapshot taken before the interval elapsed")
	}
	if matches, _ := filepath.Glob(filepath.Join(env.dataDir, tempPattern)); len(matches) != 0 {
		t.Errorf("scratch files left behind: %v", matches)
	}
}

func TestShutdownUploadsFinalSegmentAndSnapshot(t *testing.T) {
	env := newTestEnv(t)
	b := env.backupper(0, 0)
	b.Start(context.Background())
	// Let the first pass finish, then seal a segment "during shutdown".
	deadline := time.Now().Add(5 * time.Second)
	for {
		if snaps, _ := listSnapshots(context.Background(), env.client, testPrefix); len(snaps) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first pass never snapshotted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	name := writeSegment(t, env.logsDir, env.now, true)
	writeDB(t, env.dbPath, "at-shutdown")
	env.now = env.now.Add(time.Second)

	b.Shutdown(10 * time.Second)

	if _, ok := env.fake.Object(testPrefix + logsPrefix + name + "/" + sealMarker); !ok {
		t.Fatal("segment sealed at shutdown was not uploaded")
	}
	snaps, _ := listSnapshots(context.Background(), env.client, testPrefix)
	if len(snaps) != 2 {
		t.Fatalf("snapshots after shutdown = %d, want 2", len(snaps))
	}
	b.Shutdown(10 * time.Second) // idempotent
	var nilB *Backupper
	nilB.Shutdown(time.Second)
}

// TestBackupRestoreRoundTrip drives the real log engine: logs written and
// sealed on one data dir must be searchable after restoring into an empty one.
func TestBackupRestoreRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	eng, err := engine.NewStore(env.logsDir, nil, logsingest.PIIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var entries []store.LogEntry
	for i := 0; i < 50; i++ {
		entries = append(entries, store.LogEntry{
			Timestamp: time.Now(), Level: "ERROR", Service: "billing",
			Message: fmt.Sprintf("restore-canary %d", i),
		})
	}
	if _, err := logadapter.New(eng).BatchInsert(ctx, entries); err != nil {
		t.Fatal(err)
	}
	if err := eng.SealCurrentHour(); err != nil {
		t.Fatal(err)
	}
	eng.Close()

	env.now = time.Now()
	env.backupper(0, 0).RunOnce(ctx)

	target := t.TempDir()
	report, err := Restore(ctx, RestoreOptions{
		Client:  env.client,
		Prefix:  testPrefix,
		LogsDir: filepath.Join(target, "logs"),
		DBPath:  filepath.Join(target, "opentrace.db"),
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if report.SegmentsRestored != 1 || report.Snapshot == "" {
		t.Fatalf("report = %+v", report)
	}
	if got := readNote(t, filepath.Join(target, "opentrace.db")); got != "original" {
		t.Fatalf("restored db note = %q", got)
	}

	restored, err := engine.NewStore(filepath.Join(target, "logs"), nil, logsingest.PIIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	found, err := logadapter.New(restored).Search(ctx, store.LogSearchParams{Query: "restore-canary", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != len(entries) {
		t.Fatalf("found %d restored entries, want %d", len(found), len(entries))
	}

	// Restoring again is idempotent for segments and leaves no staging dir.
	report, err = Restore(ctx, RestoreOptions{
		Client: env.client, Prefix: testPrefix,
		LogsDir: filepath.Join(target, "logs"), DBPath: filepath.Join(target, "opentrace.db"),
	})
	if err != nil || report.SegmentsPresent != 1 || report.SegmentsRestored != 0 {
		t.Fatalf("second restore = %+v, %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(target, restoreStaging)); !os.IsNotExist(err) {
		t.Errorf("staging dir left behind: %v", err)
	}
}

func TestRestoreIgnoresIncompleteAndHostileSegments(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.backupper(0, 0).RunOnce(ctx) // snapshot only
	env.fake.PutObject(testPrefix+logsPrefix+"2026-12-01T00/chunk_000.col", []byte("x"))
	env.fake.PutObject(testPrefix+logsPrefix+"..evil/"+sealMarker, []byte("ok"))

	target := t.TempDir()
	report, err := Restore(ctx, RestoreOptions{
		Client: env.client, Prefix: testPrefix,
		LogsDir: filepath.Join(target, "logs"), DBPath: filepath.Join(target, "opentrace.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.SegmentsRestored != 0 {
		t.Fatalf("restored %d segments, want 0", report.SegmentsRestored)
	}
	entries, _ := os.ReadDir(filepath.Join(target, "logs"))
	if len(entries) != 0 {
		t.Fatalf("logs dir not empty: %v", entries)
	}
}

func TestRestorePicksNamedSnapshot(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	b := env.backupper(0, 0)
	b.RunOnce(ctx)
	first := env.now.UTC().Format(snapshotLayout)
	writeDB(t, env.dbPath, "second")
	env.now = env.now.Add(DefaultSnapshotInterval)
	b.RunOnce(ctx)

	target := filepath.Join(t.TempDir(), "opentrace.db")
	_, err := Restore(ctx, RestoreOptions{
		Client: env.client, Prefix: testPrefix, LogsDir: filepath.Join(filepath.Dir(target), "logs"),
		DBPath: target, Snapshot: snapshotPrefix + first + snapshotSuffix,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := readNote(t, target); got != "original" {
		t.Fatalf("restored note = %q, want the first snapshot", got)
	}
	if _, err := Restore(ctx, RestoreOptions{Client: env.client, Prefix: testPrefix,
		LogsDir: t.TempDir(), DBPath: target, Snapshot: "nope"}); err == nil {
		t.Fatal("unknown snapshot accepted")
	}
}
