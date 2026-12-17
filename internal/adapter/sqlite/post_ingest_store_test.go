package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/adham90/opentrace/pkg/store"
)

// postIngestEntries is a batch mixing repeated and distinct error groups,
// several environments and users, an entry without a user and a non-error.
func postIngestEntries() []store.LogEntry {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mk := func(id int64, fp, env, user string, sec int) store.LogEntry {
		return store.LogEntry{
			ID: id, Level: "error", Service: "api", Environment: env,
			ExceptionClass: "Timeout", Message: "boom " + fp, ErrorFingerprint: fp,
			SourceFile: "app/x.rb", SourceLine: 10, UserID: user,
			Metadata:  map[string]any{"n": id},
			Timestamp: base.Add(time.Duration(sec) * time.Second),
		}
	}
	return []store.LogEntry{
		mk(1, "fp1", "production", "u1", 0),
		mk(2, "fp1", "production", "u2", 1),
		mk(3, "fp2", "production", "u1", 2),
		mk(4, "fp1", "staging", "u1", 3),
		mk(5, "fp1", "production", "u1", 4),
		mk(6, "fp2", "production", "", 5),
		{ID: 7, Level: "info", Service: "api", Environment: "production", Message: "ok", Timestamp: base},
	}
}

// dumpRows renders every row of query as one line, for comparing end states.
func dumpRows(t *testing.T, db *bun.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan: %v", err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			parts[i] = fmt.Sprint(v)
		}
		out = append(out, strings.Join(parts, "|"))
	}
	return out
}

const (
	dumpErrorGroups = `SELECT fingerprint, environment, service, exception_class, message, source_file,
		source_line, first_seen_at, last_seen_at, last_log_id, occurrence_count, seen_in_envs, status,
		reopened_count FROM error_groups ORDER BY fingerprint, environment`
	dumpErrorImpacts = `SELECT error_fingerprint, environment, user_id, service, occurrence_count,
		last_context, last_log_id FROM error_impacts ORDER BY error_fingerprint, environment, user_id`
)

// TestPostIngestStore_MatchesPerEntryWrites pins that the batched transaction
// leaves error groups and impacts exactly as upserting each entry in turn did.
func TestPostIngestStore_MatchesPerEntryWrites(t *testing.T) {
	ctx := context.Background()
	entries := postIngestEntries()

	perEntry := setupTestDB(t)
	groups := NewErrorGroupStore(perEntry)
	impacts := NewErrorImpactStore(perEntry)
	for _, e := range entries {
		if err := groups.Upsert(ctx, e); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		if err := impacts.TrackImpact(ctx, e.ErrorFingerprint, e.Environment, e.UserID, e.Metadata, e.ID, e.Service); err != nil {
			t.Fatalf("TrackImpact: %v", err)
		}
	}

	batched := setupTestDB(t)
	if err := NewPostIngestStore(batched).ApplyPostIngest(ctx, store.PostIngestBatch{Entries: entries}); err != nil {
		t.Fatalf("ApplyPostIngest: %v", err)
	}

	for _, q := range []string{dumpErrorGroups, dumpErrorImpacts} {
		want := dumpRows(t, perEntry, q)
		if len(want) == 0 {
			t.Fatalf("per-entry path wrote no rows for %q", q)
		}
		got := dumpRows(t, batched, q)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("batched rows differ from per-entry rows\n got: %q\nwant: %q", got, want)
		}
	}
}

// TestPostIngestStore_ReopensResolvedGroups covers the reopen pass: one reopen
// and one event per resolved row, however many occurrences the batch carries.
func TestPostIngestStore_ReopensResolvedGroups(t *testing.T) {
	ctx := context.Background()
	db := setupTestDB(t)
	s := NewPostIngestStore(db)
	entries := postIngestEntries()

	if err := s.ApplyPostIngest(ctx, store.PostIngestBatch{Entries: entries}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if err := NewErrorGroupStore(db).Resolve(ctx, "fp1", "production", "fixed"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := s.ApplyPostIngest(ctx, store.PostIngestBatch{Entries: entries}); err != nil {
		t.Fatalf("second apply: %v", err)
	}

	eg, err := NewErrorGroupStore(db).Get(ctx, "fp1", "production")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if eg.Status != store.ErrorGroupUnresolved || eg.ReopenedCount != 1 || eg.OccurrenceCount != 6 {
		t.Errorf("status=%s reopened=%d occurrences=%d, want unresolved/1/6", eg.Status, eg.ReopenedCount, eg.OccurrenceCount)
	}
	events := dumpRows(t, db, `SELECT fingerprint, environment, action FROM error_group_events WHERE action = 'reopened'`)
	if len(events) != 1 || events[0] != "fp1|production|reopened" {
		t.Errorf("reopen events = %q, want one for fp1/production", events)
	}
}

// TestPostIngestStore_CodeEntitiesAndDeploys covers the two non-error writes.
func TestPostIngestStore_CodeEntitiesAndDeploys(t *testing.T) {
	ctx := context.Background()
	db := setupTestDB(t)
	s := NewPostIngestStore(db)
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	batch := store.PostIngestBatch{
		CodeEntityErrors: []store.CodeEntityErrorHit{
			{EntityType: store.CodeEntityFile, EntityName: "app/x.rb", Service: "api", Count: 3},
			{EntityType: store.CodeEntityFile, EntityName: "app/y.rb", Service: "api", Count: 1},
		},
		Deploys: []store.Deploy{
			{CommitHash: "abc", Service: "api", Environment: "production", FirstSeenAt: seen},
			{CommitHash: "", Service: "api", Environment: "production"},
		},
	}
	for range 2 {
		if err := s.ApplyPostIngest(ctx, batch); err != nil {
			t.Fatalf("ApplyPostIngest: %v", err)
		}
	}

	ce, err := NewCodeEntityStore(db).GetByName(ctx, store.CodeEntityFile, "app/x.rb", "api")
	if err != nil {
		t.Fatalf("GetByName: %v", err)
	}
	if ce.ErrorCount != 6 || ce.LastErrorAt == nil {
		t.Errorf("app/x.rb error_count=%d last_error_at=%v, want 6 and set", ce.ErrorCount, ce.LastErrorAt)
	}
	deploys := dumpRows(t, db, `SELECT commit_hash, service, environment, first_seen_at FROM deploys`)
	if len(deploys) != 1 || deploys[0] != "abc|api|production|2026-12-01T10:00:00Z" {
		t.Errorf("deploys = %q, want the one commit-carrying sighting once", deploys)
	}
}

// TestPostIngestStore_LargeBatchSpansChunks exercises more distinct rows than
// one statement carries.
func TestPostIngestStore_LargeBatchSpansChunks(t *testing.T) {
	ctx := context.Background()
	db := setupTestDB(t)
	n := batchChunkRows*2 + 7
	entries := make([]store.LogEntry, n)
	hits := make([]store.CodeEntityErrorHit, n)
	for i := range entries {
		fp := fmt.Sprintf("fp%d", i)
		entries[i] = store.LogEntry{
			ID: int64(i + 1), Level: "error", Service: "api", Environment: "production",
			ErrorFingerprint: fp, UserID: "u", Timestamp: time.Now(),
		}
		hits[i] = store.CodeEntityErrorHit{EntityType: store.CodeEntityFile, EntityName: fp + ".rb", Service: "api", Count: 1}
	}
	if err := NewPostIngestStore(db).ApplyPostIngest(ctx, store.PostIngestBatch{Entries: entries, CodeEntityErrors: hits}); err != nil {
		t.Fatalf("ApplyPostIngest: %v", err)
	}
	for table, want := range map[string]int{"error_groups": n, "error_impacts": n, "code_entities": n} {
		got := dumpRows(t, db, "SELECT COUNT(*) FROM "+table)
		if got[0] != fmt.Sprint(want) {
			t.Errorf("%s rows = %s, want %d", table, got[0], want)
		}
	}
}

func TestPostIngestBatch_IsEmpty(t *testing.T) {
	info := []store.LogEntry{{Level: "info", Message: "ok"}}
	if !(store.PostIngestBatch{Entries: info}).IsEmpty() {
		t.Error("a batch of plain logs should have no metadata work")
	}
	withError := []store.LogEntry{{Level: "error", ErrorFingerprint: "fp"}}
	if (store.PostIngestBatch{Entries: withError}).IsEmpty() {
		t.Error("a batch with an error fingerprint has work")
	}
}
