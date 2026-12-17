-- Token scopes list their environments explicitly; the "*" wildcard is gone.
-- Rewrite every scope that still holds "*" (the 000001 backfill gave one to
-- each pre-multi-env user with an MCP token) to its explicit environments plus
-- 'production', the default environment.
UPDATE users
SET allowed_environments = (
    SELECT json_group_array(env) FROM (
        SELECT 'production' AS env
        UNION
        SELECT value FROM json_each(users.allowed_environments) WHERE value <> '*'
    )
)
WHERE json_valid(allowed_environments)
  AND EXISTS (SELECT 1 FROM json_each(users.allowed_environments) WHERE value = '*');
