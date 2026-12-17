package remote

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/adham90/opentrace/internal/backup"
	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/adham90/opentrace/internal/logstore/engine"
)

// restoreStaging is the directory, beside the logs directory, where a segment
// is assembled before being renamed into place. It lives outside the logs
// directory so the segment scanner never loads a half-downloaded segment.
const restoreStaging = ".restore-staging"

// RestoreOptions selects what to rebuild from the bucket.
type RestoreOptions struct {
	Client  *s3.Client
	Prefix  string
	LogsDir string
	DBPath  string
	// Snapshot picks a database snapshot by object name or key; empty means
	// the newest.
	Snapshot string
}

// RestoreReport summarizes a restore.
type RestoreReport struct {
	SegmentsRestored int
	SegmentsPresent  int
	SegmentsSkipped  int
	Snapshot         string
}

// Restore rebuilds a data directory from the bucket: every complete remote
// segment missing locally is downloaded, then the chosen SQLite snapshot is
// restored through backup.Restore (which verifies it and keeps a safety copy
// of any existing database). The server must not be running.
func Restore(ctx context.Context, opts RestoreOptions) (*RestoreReport, error) {
	report := &RestoreReport{}
	snap, err := pickSnapshot(ctx, opts)
	if err != nil {
		return report, err
	}
	if err := restoreSegments(ctx, opts, report); err != nil {
		return report, err
	}
	if err := restoreSnapshot(ctx, opts, snap); err != nil {
		return report, err
	}
	report.Snapshot = snap
	return report, nil
}

func restoreSegments(ctx context.Context, opts RestoreOptions, report *RestoreReport) error {
	segs, err := listRemoteSegments(ctx, opts.Client, opts.Prefix)
	if err != nil {
		return err
	}
	staging := filepath.Join(filepath.Dir(opts.LogsDir), restoreStaging)
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("clearing restore staging dir: %w", err)
	}
	defer os.RemoveAll(staging)
	if err := os.MkdirAll(opts.LogsDir, 0o755); err != nil {
		return fmt.Errorf("creating logs dir: %w", err)
	}

	names := make([]string, 0, len(segs))
	for name, seg := range segs {
		if seg.complete && validSegmentName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		local := filepath.Join(opts.LogsDir, name)
		if engine.IsSealComplete(local) {
			report.SegmentsPresent++
			continue
		}
		if !dirEmptyOrMissing(local) {
			slog.Warn("restore: local segment directory holds unsealed data; leaving it alone", "segment", name)
			report.SegmentsSkipped++
			continue
		}
		if err := downloadSegment(ctx, opts.Client, segs[name], filepath.Join(staging, name), local); err != nil {
			return fmt.Errorf("segment %s: %w", name, err)
		}
		report.SegmentsRestored++
	}
	return nil
}

// validSegmentName accepts only engine-shaped directory names, so a crafted
// key in the bucket cannot write outside the logs directory.
func validSegmentName(name string) bool {
	_, err := timeParseSegment(name)
	return err == nil
}

// downloadSegment fetches a segment into stage, marker last, then renames the
// finished directory to dest.
func downloadSegment(ctx context.Context, c *s3.Client, seg *remoteSegment, stage, dest string) error {
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return err
	}
	keys := append([]string(nil), seg.keys...)
	sort.SliceStable(keys, func(i, j int) bool {
		return !strings.HasSuffix(keys[i], "/"+sealMarker) && strings.HasSuffix(keys[j], "/"+sealMarker)
	})
	for _, key := range keys {
		name := path.Base(key)
		if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		if err := downloadFile(ctx, c, key, filepath.Join(stage, name)); err != nil {
			return err
		}
	}
	os.Remove(dest)
	return os.Rename(stage, dest)
}

func downloadFile(ctx context.Context, c *s3.Client, key, dest string) error {
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := c.Get(ctx, key, f); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func dirEmptyOrMissing(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return os.IsNotExist(err)
	}
	return len(entries) == 0
}

// pickSnapshot resolves the snapshot key to restore.
func pickSnapshot(ctx context.Context, opts RestoreOptions) (string, error) {
	snaps, err := listSnapshots(ctx, opts.Client, opts.Prefix)
	if err != nil {
		return "", err
	}
	if len(snaps) == 0 {
		return "", errors.New("no database snapshots found in the bucket")
	}
	if opts.Snapshot == "" {
		return snaps[len(snaps)-1].key, nil
	}
	for _, s := range snaps {
		if s.key == opts.Snapshot || path.Base(s.key) == opts.Snapshot {
			return s.key, nil
		}
	}
	return "", fmt.Errorf("snapshot %q not found in the bucket", opts.Snapshot)
}

// restoreSnapshot downloads and decompresses a snapshot next to the database,
// then hands it to backup.Restore for verification and the atomic swap.
func restoreSnapshot(ctx context.Context, opts RestoreOptions, key string) error {
	dir := filepath.Dir(opts.DBPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	gzPath := filepath.Join(dir, ".backup-tmp-restore.db.gz")
	rawPath := filepath.Join(dir, ".backup-tmp-restore.db")
	defer os.Remove(gzPath)
	defer os.Remove(rawPath)

	if err := downloadFile(ctx, opts.Client, key, gzPath); err != nil {
		return err
	}
	if err := gunzipFile(gzPath, rawPath); err != nil {
		return fmt.Errorf("decompressing snapshot: %w", err)
	}
	return backup.Restore(ctx, rawPath, opts.DBPath)
}

func gunzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer zr.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, zr); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
