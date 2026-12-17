package store

// PostIngestBatch is the metadata work derived from one ingest batch.
type PostIngestBatch struct {
	// Entries are the inserted log entries, with their store-assigned IDs.
	// Error/fatal entries carrying a fingerprint update error groups, and those
	// with a user ID also update error impact.
	Entries []LogEntry

	// CodeEntityErrors are the code entities the batch's errors pointed at,
	// already counted per entity.
	CodeEntityErrors []CodeEntityErrorHit

	// Deploys are the distinct (commit, service, environment) sightings.
	Deploys []Deploy
}

// CodeEntityErrorHit is one code entity's error count within a batch.
type CodeEntityErrorHit struct {
	EntityType CodeEntityType
	EntityName string
	Service    string
	Count      int
}

// IsEmpty reports whether the batch has no metadata work at all.
func (b PostIngestBatch) IsEmpty() bool {
	if len(b.CodeEntityErrors) > 0 || len(b.Deploys) > 0 {
		return false
	}
	for i := range b.Entries {
		if b.Entries[i].ErrorFingerprint != "" {
			return false
		}
	}
	return true
}
