package tools

import (
	"testing"
	"time"
)

// ResolveWindow is the one place a tool's window is decided: "since" must be
// honoured rather than silently replaced by the default.
func TestResolveWindow_UsesSince(t *testing.T) {
	got, label, err := ResolveWindow(map[string]any{"since": "6h"}, "1h")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d := time.Since(got); d < 5*time.Hour+50*time.Minute || d > 6*time.Hour+10*time.Minute {
		t.Errorf("since=6h resolved to %v ago", d)
	}
	if label == "" {
		t.Error("window label is empty")
	}
}

func TestResolveWindow_DefaultsWhenAbsent(t *testing.T) {
	got, label, err := ResolveWindow(map[string]any{}, "24h")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d := time.Since(got); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("default window resolved to %v ago, want ~24h", d)
	}
	if label != "24h" {
		t.Errorf("label = %q, want the default it applied", label)
	}
}

// A typo must not fall back to the default. Silently answering about a
// different window than the one asked for is the whole bug being fixed here.
func TestResolveWindow_RejectsMalformed(t *testing.T) {
	for _, bad := range []string{"yesterday", "6", "6 hours", "-1h"} {
		if _, _, err := ResolveWindow(map[string]any{"since": bad}, "1h"); err == nil {
			t.Errorf("since=%q was accepted; it should be rejected, not defaulted", bad)
		}
	}
}
