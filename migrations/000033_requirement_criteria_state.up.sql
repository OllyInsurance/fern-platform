-- A criterion's master-list state and its other ids, imported with the
-- registry (PUT /api/v1/requirements). A per-AC run that does not prove a
-- criterion shows its state as the not-run reason; links and per-AC results
-- may name a criterion by an alias (an older registry id).
ALTER TABLE requirement_criteria
    ADD COLUMN IF NOT EXISTS state   VARCHAR(64) NOT NULL DEFAULT '', -- decided | needs_decision | no_live_spec | not_built | blocked[:<ticket>]
    ADD COLUMN IF NOT EXISTS aliases TEXT        NOT NULL DEFAULT ''; -- comma-separated other ids

-- run=latest and the run list find per-AC runs by this marker.
CREATE INDEX IF NOT EXISTS idx_test_runs_coverage ON test_runs ((metadata->>'coverage'));
