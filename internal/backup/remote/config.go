// Package remote ships OpenTrace's data off the box to an S3-compatible bucket
// and rebuilds a data directory from it.
//
// Bucket layout under the configured prefix:
//
//	logs/<segment>/<file>          one sealed log segment per directory,
//	                               .seal_complete uploaded last
//	db/opentrace-<UTC stamp>.db.gz gzip'd VACUUM INTO snapshots of SQLite
package remote

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/adham90/opentrace/internal/backup/s3"
)

// Environment variables that configure off-box backups. Backups are disabled
// unless EnvURL is set.
const (
	EnvURL             = "OPENTRACE_BACKUP_URL"
	EnvEndpoint        = "OPENTRACE_BACKUP_ENDPOINT"
	EnvRegion          = "OPENTRACE_BACKUP_REGION"
	EnvAccessKeyID     = "OPENTRACE_BACKUP_ACCESS_KEY_ID"
	EnvSecretAccessKey = "OPENTRACE_BACKUP_SECRET_ACCESS_KEY"
	EnvPathStyle       = "OPENTRACE_BACKUP_PATH_STYLE"
	EnvInterval        = "OPENTRACE_BACKUP_INTERVAL"
	EnvKeepSnapshots   = "OPENTRACE_BACKUP_KEEP_SNAPSHOTS"
	EnvShutdownTimeout = "OPENTRACE_BACKUP_SHUTDOWN_TIMEOUT"
)

const (
	// DefaultSnapshotInterval is how often SQLite is snapshotted to the bucket.
	DefaultSnapshotInterval = 6 * time.Hour
	// minSnapshotInterval stops a typo like "6s" from hammering the bucket
	// with full database copies.
	minSnapshotInterval = 5 * time.Minute
	// DefaultKeepSnapshots keeps a week of snapshots at the default interval.
	DefaultKeepSnapshots = 28
	// DefaultShutdownTimeout bounds the final upload on graceful shutdown.
	// Container runtimes send SIGKILL after their own grace period (10s by
	// default in Docker), so deployments should raise that to match.
	DefaultShutdownTimeout = 60 * time.Second
)

// Settings is the parsed backup configuration.
type Settings struct {
	S3               s3.Config
	Prefix           string
	SnapshotInterval time.Duration
	KeepSnapshots    int
	ShutdownTimeout  time.Duration
}

// SettingsFromEnv reads the backup configuration. It returns (nil, nil) when
// EnvURL is unset, and an error for any setting that is present but invalid,
// so a misconfigured backup fails loudly at startup instead of silently never
// running.
func SettingsFromEnv(getenv func(string) string) (*Settings, error) {
	raw := strings.TrimSpace(getenv(EnvURL))
	if raw == "" {
		return nil, nil
	}
	bucket, prefix, err := parseBucketURL(raw)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimSpace(getenv(EnvEndpoint))
	pathStyle := endpoint != ""
	if v := getenv(EnvPathStyle); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvPathStyle, err)
		}
		pathStyle = b
	}
	s := &Settings{
		S3: s3.Config{
			Endpoint:  endpoint,
			Region:    strings.TrimSpace(getenv(EnvRegion)),
			Bucket:    bucket,
			PathStyle: pathStyle,
			Creds: s3.Credentials{
				AccessKeyID:     strings.TrimSpace(getenv(EnvAccessKeyID)),
				SecretAccessKey: strings.TrimSpace(getenv(EnvSecretAccessKey)),
			},
		},
		Prefix:           prefix,
		SnapshotInterval: DefaultSnapshotInterval,
		KeepSnapshots:    DefaultKeepSnapshots,
		ShutdownTimeout:  DefaultShutdownTimeout,
	}
	if s.S3.Creds.AccessKeyID == "" || s.S3.Creds.SecretAccessKey == "" {
		return nil, fmt.Errorf("%s is set but %s / %s are missing", EnvURL, EnvAccessKeyID, EnvSecretAccessKey)
	}
	if err := s.applyTuning(getenv); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Settings) applyTuning(getenv func(string) string) error {
	if v := getenv(EnvInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%s: %w", EnvInterval, err)
		}
		if d < minSnapshotInterval {
			return fmt.Errorf("%s must be at least %s, got %s", EnvInterval, minSnapshotInterval, d)
		}
		s.SnapshotInterval = d
	}
	if v := getenv(EnvKeepSnapshots); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("%s must be a positive integer, got %q", EnvKeepSnapshots, v)
		}
		s.KeepSnapshots = n
	}
	if v := getenv(EnvShutdownTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("%s must be a non-negative duration, got %q", EnvShutdownTimeout, v)
		}
		s.ShutdownTimeout = d
	}
	return nil
}

// parseBucketURL splits s3://bucket/some/prefix into the bucket and a prefix
// that is either empty or ends in "/".
func parseBucketURL(raw string) (string, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", EnvURL, err)
	}
	if u.Scheme != "s3" {
		return "", "", fmt.Errorf("%s must look like s3://bucket/prefix, got scheme %q", EnvURL, u.Scheme)
	}
	if u.Host == "" {
		return "", "", errors.New(EnvURL + " is missing the bucket name")
	}
	prefix := strings.Trim(u.Path, "/")
	if prefix != "" {
		prefix += "/"
	}
	return u.Host, prefix, nil
}

// Describe renders the destination for logs, without credentials.
func (s *Settings) Describe() string {
	return "s3://" + s.S3.Bucket + "/" + s.Prefix
}
