package ingest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/adham90/opentrace/pkg/store"
)

// recordingPostIngestStore captures each ApplyPostIngest batch.
type recordingPostIngestStore struct {
	mu      sync.Mutex
	batches []store.PostIngestBatch
}

func (m *recordingPostIngestStore) ApplyPostIngest(_ context.Context, b store.PostIngestBatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batches = append(m.batches, b)
	return nil
}

func (m *recordingPostIngestStore) snapshot() []store.PostIngestBatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.PostIngestBatch(nil), m.batches...)
}

// TestProcessAfterInsert_OnePostIngestCallPerBatch pins that with a
// PostIngestStore wired, a batch's metadata goes to it in one call — code
// entities counted per file, deploys deduped — and the per-store fallbacks
// stay idle.
func TestProcessAfterInsert_OnePostIngestCallPerBatch(t *testing.T) {
	pi := &recordingPostIngestStore{}
	eg := &mockErrorGroupStore{}
	ds := &recordingDeployStore{}
	h := &Handler{LogStore: &mockLogStore{}, PostIngestStore: pi, ErrorGroupStore: eg, DeployStore: ds}

	body := `[
		{"level":"error","message":"a","service":"api","env":"production","version":"abc","error_class":"E","source_file":"app/x.rb","body":{"backtrace":"app/x.rb:1:in 'a'\napp/y.rb:2:in 'b'"}},
		{"level":"error","message":"b","service":"api","env":"production","version":"abc","error_class":"E","source_file":"app/x.rb","body":{"backtrace":"app/y.rb:2:in 'b'"}},
		{"level":"info","message":"c","service":"api","env":"production","version":"abc","source_file":"app/z.rb"}
	]`
	rec := post(t, h, "/api/logs", body, "application/json", false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	waitFor(t, "ApplyPostIngest", func() bool { return len(pi.snapshot()) == 1 })
	b := pi.snapshot()[0]
	if len(b.Entries) != 3 {
		t.Errorf("entries = %d, want 3", len(b.Entries))
	}
	counts := map[string]int{}
	for _, hit := range b.CodeEntityErrors {
		counts[hit.EntityName+"@"+hit.Service] += hit.Count
	}
	want := map[string]int{"app/x.rb@api": 2, "app/y.rb@api": 2}
	if len(counts) != len(want) || counts["app/x.rb@api"] != 2 || counts["app/y.rb@api"] != 2 {
		t.Errorf("code entity hits = %v, want %v", counts, want)
	}
	if len(b.Deploys) != 1 || b.Deploys[0].CommitHash != "abc" {
		t.Errorf("deploys = %+v, want one sighting of abc", b.Deploys)
	}
	if got := eg.snapshot(); len(got) != 0 {
		t.Errorf("per-store error group path ran %d times alongside the batch store", len(got))
	}
	if got := ds.snapshot(); len(got) != 0 {
		t.Errorf("per-store deploy path ran %d times alongside the batch store", len(got))
	}
}
