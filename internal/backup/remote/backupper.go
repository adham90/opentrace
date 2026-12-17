package remote

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/adham90/opentrace/internal/safe"
)

const (
	// logsPrefix and dbPrefix name the two halves of the bucket layout.
	logsPrefix = "logs/"
	dbPrefix   = "db/"
	// segmentScanInterval is how often the logs directory is checked for newly
	// sealed segments. Segments seal hourly, so this bounds the lag after a seal.
	segmentScanInterval = time.Minute
	// pruneInterval is how often remote segments past retention are deleted.
	pruneInterval = time.Hour
	// opTimeout bounds one scheduled backup pass so a hung store cannot wedge
	// the loop forever.
	opTimeout = 30 * time.Minute
	// tempPattern names scratch files in the data directory; leftovers from a
	// crash are removed on start.
	tempPattern = ".backup-tmp-*"
)

// RetentionFunc reports the current log retention; zero means keep forever.
type RetentionFunc func(context.Context) (time.Duration, error)

// Options configures a Backupper.
type Options struct {
	Client           *s3.Client
	Prefix           string
	LogsDir          string
	DBPath           string
	SnapshotInterval time.Duration
	KeepSnapshots    int
	Retention        RetentionFunc
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Backupper continuously copies sealed log segments and periodic SQLite
// snapshots to a bucket. Every exported method is safe for concurrent use;
// backup passes are serialized.
type Backupper struct {
	opts Options

	// opMu serializes backup passes (scheduled and shutdown).
	opMu sync.Mutex
	// uploaded holds segment directory names already complete in the bucket.
	uploaded map[string]bool
	// stateLoaded is true once the bucket has been listed; until then segment
	// sync would re-upload everything, so it waits.
	stateLoaded  bool
	lastSnapshot time.Time
	lastPrune    time.Time
	// retention is the last value read from RetentionFunc, kept so the
	// shutdown pass can honour it after the database is closed.
	retention time.Duration

	stopOnce sync.Once
	cancel   context.CancelFunc
	done     chan struct{}
}

// New returns a Backupper; call Start to run it.
func New(opts Options) *Backupper {
	if opts.SnapshotInterval <= 0 {
		opts.SnapshotInterval = DefaultSnapshotInterval
	}
	if opts.KeepSnapshots <= 0 {
		opts.KeepSnapshots = DefaultKeepSnapshots
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Backupper{opts: opts, uploaded: map[string]bool{}}
}

// Start runs the backup loop until ctx is cancelled or Shutdown is called.
func (b *Backupper) Start(ctx context.Context) {
	removeTempFiles(filepath.Dir(b.opts.DBPath))
	loopCtx, cancel := context.WithCancel(ctx)
	b.cancel = cancel
	b.done = make(chan struct{})
	safe.Go("remote-backup", func() {
		defer close(b.done)
		ticker := time.NewTicker(segmentScanInterval)
		defer ticker.Stop()
		for {
			b.RunOnce(loopCtx)
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// RunOnce performs one scheduled pass: load bucket state if needed, refresh
// retention, upload new segments, prune expired ones, and snapshot SQLite when
// the interval has elapsed. Errors are logged; the next pass retries.
func (b *Backupper) RunOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	b.opMu.Lock()
	defer b.opMu.Unlock()

	if err := b.loadState(ctx); err != nil {
		logPassError("listing backup bucket failed", err)
		return
	}
	b.refreshRetention(ctx)
	if _, err := b.syncSegments(ctx); err != nil {
		logPassError("uploading log segments failed", err)
	}
	now := b.opts.Now()
	if now.Sub(b.lastPrune) >= pruneInterval {
		if err := b.pruneRemote(ctx); err != nil {
			logPassError("pruning remote log segments failed", err)
		} else {
			b.lastPrune = now
		}
	}
	if now.Sub(b.lastSnapshot) >= b.opts.SnapshotInterval {
		if err := b.snapshot(ctx); err != nil {
			logPassError("database snapshot upload failed", err)
		}
	}
}

// Shutdown stops the loop and runs a final pass: any segment sealed during
// shutdown is uploaded and SQLite is snapshotted, bounded by timeout. It must
// run after the log store's final seal and is safe on a nil receiver.
func (b *Backupper) Shutdown(timeout time.Duration) {
	if b == nil {
		return
	}
	b.stopOnce.Do(func() {
		if b.cancel != nil {
			b.cancel()
			<-b.done
		}
		if timeout <= 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		b.opMu.Lock()
		defer b.opMu.Unlock()
		start := time.Now()
		if err := b.loadState(ctx); err != nil {
			logPassError("final backup: listing bucket failed", err)
			return
		}
		n, err := b.syncSegments(ctx)
		if err != nil {
			logPassError("final backup: uploading log segments failed", err)
		}
		if err := b.snapshot(ctx); err != nil {
			logPassError("final backup: database snapshot failed", err)
		}
		slog.Info("final off-box backup finished", "segments_uploaded", n, "elapsed_ms", time.Since(start).Milliseconds())
	})
}

// loadState lists the bucket once to learn which segments are already
// complete there and when the newest snapshot was taken, so restarts neither
// re-upload history nor snapshot sooner than the interval requires.
func (b *Backupper) loadState(ctx context.Context) error {
	if b.stateLoaded {
		return nil
	}
	remote, err := listRemoteSegments(ctx, b.opts.Client, b.opts.Prefix)
	if err != nil {
		return err
	}
	for name, seg := range remote {
		if seg.complete {
			b.uploaded[name] = true
		}
	}
	snaps, err := listSnapshots(ctx, b.opts.Client, b.opts.Prefix)
	if err != nil {
		return err
	}
	if len(snaps) > 0 {
		b.lastSnapshot = snaps[len(snaps)-1].takenAt
	}
	b.stateLoaded = true
	slog.Info("off-box backup state loaded", "remote_segments", len(b.uploaded), "snapshots", len(snaps))
	return nil
}

func (b *Backupper) refreshRetention(ctx context.Context) {
	if b.opts.Retention == nil {
		return
	}
	r, err := b.opts.Retention(ctx)
	if err != nil {
		slog.Warn("reading log retention for backups failed; keeping previous value", "error", err)
		return
	}
	b.retention = r
}

func logPassError(msg string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	slog.Error(msg, "error", err)
}

// removeTempFiles deletes scratch files a crashed snapshot left behind.
func removeTempFiles(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, tempPattern))
	for _, m := range matches {
		os.Remove(m)
	}
}
