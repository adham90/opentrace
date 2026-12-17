package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/adham90/opentrace/internal/backup/remote"
	"github.com/adham90/opentrace/internal/backup/s3"
	"github.com/adham90/opentrace/internal/config"
	"github.com/adham90/opentrace/pkg/server"
)

// remoteBackupSettings loads OPENTRACE_BACKUP_* and builds a bucket client.
// Both results are nil when off-box backups are not configured.
func remoteBackupSettings() (*remote.Settings, *s3.Client, error) {
	settings, err := remote.SettingsFromEnv(os.Getenv)
	if err != nil || settings == nil {
		return nil, nil, err
	}
	client, err := s3.New(settings.S3)
	if err != nil {
		return nil, nil, fmt.Errorf("off-box backup: %w", err)
	}
	return settings, client, nil
}

// startRemoteBackup starts continuous off-box backups when OPENTRACE_BACKUP_URL
// is set. It returns a nil Backupper (whose Shutdown is a no-op) otherwise. A
// present but invalid configuration is an error, so the server refuses to run
// believing it is backed up when it is not.
func startRemoteBackup(ctx context.Context, deps *server.Deps) (*remote.Backupper, time.Duration, error) {
	settings, client, err := remoteBackupSettings()
	if err != nil || settings == nil {
		return nil, 0, err
	}
	b := remote.New(remote.Options{
		Client:           client,
		Prefix:           settings.Prefix,
		LogsDir:          filepath.Join(deps.Cfg.DataDir, "logs"),
		DBPath:           deps.Cfg.DatabasePath(),
		SnapshotInterval: settings.SnapshotInterval,
		KeepSnapshots:    settings.KeepSnapshots,
		Retention:        logRetention(deps),
	})
	b.Start(ctx)
	slog.Info("off-box backups enabled",
		"destination", settings.Describe(),
		"snapshot_interval", settings.SnapshotInterval.String(),
		"keep_snapshots", settings.KeepSnapshots)
	return b, settings.ShutdownTimeout, nil
}

// logRetention reads the configured log retention (0 = keep forever), the same
// setting the local retention:prune job applies.
func logRetention(deps *server.Deps) remote.RetentionFunc {
	return func(ctx context.Context) (time.Duration, error) {
		if deps.SettingsStore == nil {
			return 0, nil
		}
		r, err := deps.SettingsStore.GetRetention(ctx)
		if err != nil {
			return 0, err
		}
		return time.Duration(r.RetentionDays) * 24 * time.Hour, nil
	}
}

// runRemoteRestore rebuilds the data directory from the backup bucket.
func runRemoteRestore(cfg *config.Config, snapshot string) error {
	settings, client, err := remoteBackupSettings()
	if err != nil {
		return err
	}
	if settings == nil {
		return fmt.Errorf("--from-remote needs %s and its credentials to be set", remote.EnvURL)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("creating data directory: %w", err)
	}
	slog.Info("restoring from off-box backup", "source", settings.Describe(), "data_dir", cfg.DataDir)
	report, err := remote.Restore(context.Background(), remote.RestoreOptions{
		Client:   client,
		Prefix:   settings.Prefix,
		LogsDir:  filepath.Join(cfg.DataDir, "logs"),
		DBPath:   cfg.DatabasePath(),
		Snapshot: snapshot,
	})
	if err != nil {
		return err
	}
	slog.Info("off-box restore completed",
		"snapshot", report.Snapshot,
		"segments_restored", report.SegmentsRestored,
		"segments_already_present", report.SegmentsPresent,
		"segments_skipped", report.SegmentsSkipped)
	return nil
}
