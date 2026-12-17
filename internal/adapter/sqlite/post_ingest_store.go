package sqlite

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"

	"github.com/adham90/opentrace/pkg/store"
)

type postIngestStore struct {
	db *bun.DB
}

// NewPostIngestStore creates a PostIngestStore backed by SQLite.
func NewPostIngestStore(db *bun.DB) store.PostIngestStore {
	return &postIngestStore{db: db}
}

// ApplyPostIngest runs every metadata write for one ingest batch in a single
// transaction. Error groups are written before error impacts, which reference
// them by foreign key. A batch with nothing to record opens no transaction.
func (s *postIngestStore) ApplyPostIngest(ctx context.Context, batch store.PostIngestBatch) error {
	if batch.IsEmpty() {
		return nil
	}
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := upsertErrorGroups(ctx, tx, batch.Entries); err != nil {
			return err
		}
		if err := trackErrorImpacts(ctx, tx, batch.Entries); err != nil {
			return fmt.Errorf("tracking error impact: %w", err)
		}
		if err := incrementCodeEntityErrors(ctx, tx, batch.CodeEntityErrors); err != nil {
			return err
		}
		return recordDeploys(ctx, tx, batch.Deploys)
	})
}
