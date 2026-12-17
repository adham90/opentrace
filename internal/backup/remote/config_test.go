package remote

import (
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestSettingsFromEnvDisabledWhenUnset(t *testing.T) {
	s, err := SettingsFromEnv(envMap(nil))
	if s != nil || err != nil {
		t.Fatalf("got (%v, %v), want (nil, nil)", s, err)
	}
}

func TestSettingsFromEnv(t *testing.T) {
	s, err := SettingsFromEnv(envMap(map[string]string{
		EnvURL:             "s3://my-bucket/opentrace/prod/",
		EnvEndpoint:        "https://acct.r2.cloudflarestorage.com",
		EnvRegion:          "auto",
		EnvAccessKeyID:     "id",
		EnvSecretAccessKey: "secret",
		EnvInterval:        "2h",
		EnvKeepSnapshots:   "5",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.S3.Bucket != "my-bucket" || s.Prefix != "opentrace/prod/" {
		t.Errorf("bucket/prefix = %q / %q", s.S3.Bucket, s.Prefix)
	}
	if !s.S3.PathStyle {
		t.Error("a custom endpoint should default to path-style addressing")
	}
	if s.SnapshotInterval != 2*time.Hour || s.KeepSnapshots != 5 || s.ShutdownTimeout != DefaultShutdownTimeout {
		t.Errorf("tuning = %v / %d / %v", s.SnapshotInterval, s.KeepSnapshots, s.ShutdownTimeout)
	}
	if strings.Contains(s.Describe(), "secret") {
		t.Error("Describe leaks the secret")
	}

	aws, err := SettingsFromEnv(envMap(map[string]string{
		EnvURL: "s3://b", EnvAccessKeyID: "id", EnvSecretAccessKey: "secret",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if aws.S3.PathStyle || aws.Prefix != "" || aws.SnapshotInterval != DefaultSnapshotInterval {
		t.Errorf("AWS defaults = %+v", aws)
	}
}

func TestSettingsFromEnvRejectsBadValues(t *testing.T) {
	base := map[string]string{EnvURL: "s3://b/p", EnvAccessKeyID: "id", EnvSecretAccessKey: "secret"}
	cases := map[string]map[string]string{
		"scheme":    {EnvURL: "https://b/p"},
		"no bucket": {EnvURL: "s3:///p"},
		"no creds":  {EnvAccessKeyID: ""},
		"interval":  {EnvInterval: "soon"},
		"too often": {EnvInterval: "10s"},
		"keep":      {EnvKeepSnapshots: "0"},
		"pathstyle": {EnvPathStyle: "maybe"},
		"shutdown":  {EnvShutdownTimeout: "-1s"},
	}
	for name, override := range cases {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range override {
			m[k] = v
		}
		if _, err := SettingsFromEnv(envMap(m)); err == nil {
			t.Errorf("%s: accepted %v", name, override)
		}
	}
}
