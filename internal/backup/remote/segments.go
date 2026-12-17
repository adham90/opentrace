package remote

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/adham90/opentrace/internal/logstore/engine"
)

const (
	// sealMarker is the file whose presence makes a segment directory sealed,
	// locally (engine.IsSealComplete) and in the bucket.
	sealMarker = ".seal_complete"
	// segmentDirLayout is the segment directory name format (engine.SegmentDirName).
	segmentDirLayout = "2006-01-02T15"
)

// timeParseSegment parses a segment directory name into its hour slot.
func timeParseSegment(name string) (time.Time, error) {
	return time.Parse(segmentDirLayout, name)
}

// remoteSegment is one segment directory as seen in the bucket.
type remoteSegment struct {
	keys     []string
	complete bool
}

// listRemoteSegments groups the bucket's log objects by segment directory.
func listRemoteSegments(ctx context.Context, c *s3.Client, prefix string) (map[string]*remoteSegment, error) {
	root := prefix + logsPrefix
	segs := map[string]*remoteSegment{}
	err := c.List(ctx, root, func(o s3.Object) error {
		dir, file, ok := strings.Cut(strings.TrimPrefix(o.Key, root), "/")
		if !ok || dir == "" || file == "" {
			return nil
		}
		seg := segs[dir]
		if seg == nil {
			seg = &remoteSegment{}
			segs[dir] = seg
		}
		seg.keys = append(seg.keys, o.Key)
		if file == sealMarker {
			seg.complete = true
		}
		return nil
	})
	return segs, err
}

// syncSegments uploads every locally sealed segment the bucket does not have
// yet. Segments are immutable once sealed, so each is uploaded exactly once.
func (b *Backupper) syncSegments(ctx context.Context) (int, error) {
	entries, err := os.ReadDir(b.opts.LogsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("reading logs dir: %w", err)
	}
	cutoff := b.retentionCutoff()
	uploaded := 0
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || b.uploaded[name] {
			continue
		}
		hour, err := timeParseSegment(name)
		if err != nil || (!cutoff.IsZero() && hour.Add(time.Hour).Before(cutoff)) {
			continue
		}
		dir := filepath.Join(b.opts.LogsDir, name)
		if !engine.IsSealComplete(dir) {
			continue
		}
		if err := b.uploadSegment(ctx, dir, name); err != nil {
			return uploaded, fmt.Errorf("segment %s: %w", name, err)
		}
		b.uploaded[name] = true
		uploaded++
	}
	if uploaded > 0 {
		slog.Info("uploaded log segments to off-box backup", "count", uploaded)
	}
	return uploaded, nil
}

// uploadSegment copies one sealed segment directory. The seal marker goes
// last, so a directory interrupted mid-upload is never mistaken for complete
// by a later run or by restore; the next pass simply uploads it again.
func (b *Backupper) uploadSegment(ctx context.Context, dir, name string) error {
	files, err := segmentFiles(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		key := b.opts.Prefix + logsPrefix + name + "/" + f
		if err := b.opts.Client.PutFile(ctx, key, filepath.Join(dir, f)); err != nil {
			return err
		}
	}
	return nil
}

// segmentFiles lists a sealed segment's files with the seal marker last.
// WAL leftovers are not part of a sealed segment and are skipped.
func segmentFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	hasMarker := false
	for _, e := range entries {
		name := e.Name()
		switch {
		case !e.Type().IsRegular():
		case name == sealMarker:
			hasMarker = true
		case strings.HasSuffix(name, ".wal"), strings.HasSuffix(name, ".corrupt"):
		default:
			files = append(files, name)
		}
	}
	if !hasMarker {
		return nil, fmt.Errorf("%s is not sealed", dir)
	}
	sort.Strings(files)
	return append(files, sealMarker), nil
}

// retentionCutoff is the oldest data time still inside retention, or zero
// when logs are kept forever.
func (b *Backupper) retentionCutoff() time.Time {
	if b.retention <= 0 {
		return time.Time{}
	}
	return b.opts.Now().UTC().Add(-b.retention)
}

// pruneRemote deletes bucket segments whose hour slot ended before the
// retention cutoff. A slot is never earlier than the data it holds, so this
// errs toward keeping data, matching the local pruner's fallback rule.
func (b *Backupper) pruneRemote(ctx context.Context) error {
	cutoff := b.retentionCutoff()
	if cutoff.IsZero() {
		return nil
	}
	segs, err := listRemoteSegments(ctx, b.opts.Client, b.opts.Prefix)
	if err != nil {
		return err
	}
	deleted := 0
	for name, seg := range segs {
		hour, err := timeParseSegment(name)
		if err != nil || !hour.Add(time.Hour).Before(cutoff) {
			continue
		}
		if err := deleteSegment(ctx, b.opts.Client, seg); err != nil {
			return fmt.Errorf("segment %s: %w", name, err)
		}
		delete(b.uploaded, name)
		deleted++
	}
	if deleted > 0 {
		slog.Info("pruned expired log segments from off-box backup", "count", deleted)
	}
	return nil
}

// deleteSegment removes the seal marker first, so a prune interrupted halfway
// leaves an incomplete directory that restore ignores rather than a sealed
// segment with missing chunks.
func deleteSegment(ctx context.Context, c *s3.Client, seg *remoteSegment) error {
	keys := append([]string(nil), seg.keys...)
	sort.SliceStable(keys, func(i, j int) bool {
		return strings.HasSuffix(keys[i], "/"+sealMarker) && !strings.HasSuffix(keys[j], "/"+sealMarker)
	})
	for _, k := range keys {
		if err := c.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}
