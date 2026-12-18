DROP INDEX IF EXISTS idx_test_runs_coverage;
ALTER TABLE requirement_criteria
    DROP COLUMN IF EXISTS state,
    DROP COLUMN IF EXISTS aliases;
