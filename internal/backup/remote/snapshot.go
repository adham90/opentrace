package remote

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/backup"
	"github.com/adham90/opentrace/internal/backup/s3"
)

const (
	// snapshotPrefix and snapshotSuffix frame a snapshot object name; the
	// timestamp between them sorts lexically in time order.
	snapshotPrefix = "opentrace-"
	snapshotSuffix = ".db.gz"
	snapshotLayout = "20060102T150405Z"
)

// snapshotObject is one database snapshot in the bucket.
type snapshotObject struct {
	key     string
	takenAt time.Time
}

// listSnapshots returns the bucket's database snapshots, oldest first.
func listSnapshots(ctx context.Context, c *s3.Client, prefix string) ([]snapshotObject, error) {
	root := prefix + dbPrefix
	var snaps []snapshotObject
	err := c.List(ctx, root, func(o s3.Object) error {
		name := strings.TrimPrefix(o.Key, root)
		stamp, ok := strings.CutPrefix(name, snapshotPrefix)
		if !ok || !strings.HasSuffix(stamp, snapshotSuffix) {
			return nil
		}
		t, err := time.Parse(snapshotLayout, strings.TrimSuffix(stamp, snapshotSuffix))
		if err != nil {
			return nil
		}
		snaps = append(snaps, snapshotObject{key: o.Key, takenAt: t})
		return nil
	})
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].takenAt.Before(snaps[j].takenAt) })
	return snaps, err
}

// snapshot uploads a consistent copy of the SQLite database and trims old
// snapshots beyond the keep count. VACUUM INTO reads through the WAL without
// blocking writers, and the copy is gzip'd to a scratch file so the upload is
// streamed and signed without holding the database in memory.
func (b *Backupper) snapshot(ctx context.Context) error {
	if _, err := os.Stat(b.opts.DBPath); err != nil {
		return fmt.Errorf("database not found: %w", err)
	}
	now := b.opts.Now().UTC()
	dir := filepath.Dir(b.opts.DBPath)
	stamp := now.Format(snapshotLayout)
	rawPath := filepath.Join(dir, ".backup-tmp-"+stamp+".db")
	gzPath := rawPath + ".gz"
	defer os.Remove(rawPath)
	defer os.Remove(gzPath)

	start := time.Now()
	if err := backup.BackupForce(ctx, b.opts.DBPath, rawPath); err != nil {
		return err
	}
	if err := gzipFile(rawPath, gzPath); err != nil {
		return fmt.Errorf("compressing snapshot: %w", err)
	}
	key := b.opts.Prefix + dbPrefix + snapshotPrefix + stamp + snapshotSuffix
	if err := b.opts.Client.PutFile(ctx, key, gzPath); err != nil {
		return err
	}
	b.lastSnapshot = now
	attrs := []any{"key", key, "elapsed_ms", time.Since(start).Milliseconds()}
	if info, err := os.Stat(gzPath); err == nil {
		attrs = append(attrs, "bytes", info.Size())
	}
	slog.Info("uploaded database snapshot to off-box backup", attrs...)
	return b.trimSnapshots(ctx)
}

// trimSnapshots deletes all but the newest KeepSnapshots snapshots.
func (b *Backupper) trimSnapshots(ctx context.Context) error {
	snaps, err := listSnapshots(ctx, b.opts.Client, b.opts.Prefix)
	if err != nil {
		return err
	}
	for i := 0; i < len(snaps)-b.opts.KeepSnapshots; i++ {
		if err := b.opts.Client.Delete(ctx, snaps[i].key); err != nil {
			return err
		}
	}
	return nil
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		out.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
