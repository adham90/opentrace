package store

import (
	"context"
	"time"
)

// CodeEntityStore manages code entity risk tracking (Stage 5).
type CodeEntityStore interface {
	Upsert(ctx context.Context, params UpsertCodeEntityParams) (*CodeEntity, error)
	GetByName(ctx context.Context, entityType CodeEntityType, entityName, service string) (*CodeEntity, error)
	TopByRisk(ctx context.Context, service string, limit int) ([]CodeEntity, error)
	BatchGetRisk(ctx context.Context, entityType CodeEntityType, names []string, service string) ([]CodeEntity, error)
	IncrementError(ctx context.Context, entityType CodeEntityType, entityName, service string) error
	IncrementInvestigation(ctx context.Context, entityType CodeEntityType, entityName, service string) error
	BatchRecomputeRisk(ctx context.Context) error
	// UpsertMany records entities found by walking a repo. It never clears
	// observed: a file already seen running stays observed.
	UpsertMany(ctx context.Context, params []UpsertCodeEntityParams) (int64, error)
	// ListUnobserved returns entities that exist in code but have never been
	// touched by a trace or an error, newest walk first.
	ListUnobserved(ctx context.Context, service string, limit int) ([]CodeEntity, error)
	// Coverage counts observed vs unobserved entities for a service ("" = all).
	Coverage(ctx context.Context, service string) (CodeCoverage, error)
	Prune(ctx context.Context, olderThan time.Duration) (int64, error)
}
