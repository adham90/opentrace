package store

import "context"

// PostIngestStore applies the metadata side effects of one ingest batch —
// error groups, per-user error impact, code-entity error counts and deploy
// markers — in a single transaction, so a batch costs one commit instead of one
// per store and one per error row.
type PostIngestStore interface {
	ApplyPostIngest(ctx context.Context, batch PostIngestBatch) error
}
