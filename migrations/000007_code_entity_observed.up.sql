-- code_entities.observed separates "this code ran" from "this code exists".
--
-- Every row in this table until now got here from a stack trace or an
-- investigation, i.e. from something that actually executed. The repo walker
-- (`opentrace walk`) now also inserts every source file it finds at a commit,
-- so the table holds both. observed = 1 means traces/errors have touched the
-- entity; observed = 0 with a walk behind it means "in code, never run".
ALTER TABLE code_entities ADD COLUMN observed INTEGER NOT NULL DEFAULT 0;

UPDATE code_entities SET observed = 1
  WHERE error_count > 0 OR investigation_count > 0;

CREATE INDEX IF NOT EXISTS idx_code_entities_observed
  ON code_entities(service, observed, updated_at DESC);
