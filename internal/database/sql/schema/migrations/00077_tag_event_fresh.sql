-- +goose Up
-- freshness used to be the model column's nullness: cache-applied rows were written with a NULL verdict_model
-- to bypass the one-fresh-row index. The explicit fresh flag replaces that role so every row can record the
-- verdict's model; legacy copies recover theirs from the fresh row of the same pair or name and policy
-- version, and mechanical identity rows get their deterministic marker
ALTER TABLE tag_verdict_event ADD COLUMN fresh BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE tag_quality_event ADD COLUMN fresh BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE tag_coverage_event ADD COLUMN fresh BOOLEAN NOT NULL DEFAULT false;

-- the old one-fresh-row indexes go first: the copy backfills stamp the legacy copies with their fresh
-- row's model, which the old verdict_model-based predicates would reject as duplicates
DROP INDEX idx_tag_verdict_event_fresh_pair;
DROP INDEX idx_tag_quality_event_fresh_name;
DROP INDEX idx_tag_coverage_event_fresh;

UPDATE tag_verdict_event SET fresh = false WHERE verdict_model IS NULL;
UPDATE tag_quality_event SET fresh = false WHERE verdict_model IS NULL;
-- coverage reads the same flag: a judged applicability verdict is fresh, pending readings and operator
-- actions are not
UPDATE tag_coverage_event SET fresh = true
WHERE verdict_model IS NOT NULL AND review_outcome IS NULL
  AND class IN ('explicit', 'gray', 'missing', 'not_applies');

UPDATE tag_verdict_event t
SET verdict_model = f.verdict_model
FROM tag_verdict_event f
WHERE f.fresh
  AND NOT t.fresh
  AND t.verdict_model IS NULL
  AND f.query = t.query
  AND f.target = t.target
  AND f.policy_version = t.policy_version;

UPDATE tag_quality_event t
SET verdict_model = f.verdict_model
FROM tag_quality_event f
WHERE f.fresh
  AND NOT t.fresh
  AND t.verdict_model IS NULL
  AND f.tag_name = t.tag_name
  AND f.policy_version = t.policy_version;

UPDATE tag_identity_event
SET model = 'deterministic'
WHERE model IS NULL
  AND verdict IS NOT NULL
  AND criteria ->> 'deterministic' IS NOT NULL;

CREATE UNIQUE INDEX idx_tag_verdict_event_fresh_pair
    ON tag_verdict_event (query, target, policy_version)
    WHERE fresh;

CREATE UNIQUE INDEX idx_tag_quality_event_fresh_name
    ON tag_quality_event (tag_name, policy_version)
    WHERE fresh;

CREATE UNIQUE INDEX idx_tag_coverage_event_fresh
    ON tag_coverage_event (document_id, tag_name, text_hash, criteria_version)
    WHERE fresh;

-- +goose Down
-- the old binary wrote non-judged coverage rows and applied/not_applies actions with a NULL model, and
-- the old fresh index covered every non-null model, so restoring the old shape re-nulls them before the
-- index rebuild; the backfilled copy models take the same restoration for the verdict and quality copies
UPDATE tag_verdict_event SET verdict_model = NULL WHERE NOT fresh;
UPDATE tag_quality_event SET verdict_model = NULL WHERE NOT fresh;
UPDATE tag_coverage_event SET verdict_model = NULL WHERE NOT fresh;
DROP INDEX idx_tag_coverage_event_fresh;
CREATE UNIQUE INDEX idx_tag_coverage_event_fresh
    ON tag_coverage_event (document_id, tag_name, text_hash, criteria_version)
    WHERE verdict_model IS NOT NULL;
DROP INDEX idx_tag_quality_event_fresh_name;
CREATE UNIQUE INDEX idx_tag_quality_event_fresh_name
    ON tag_quality_event (tag_name, policy_version)
    WHERE verdict_model IS NOT NULL;
DROP INDEX idx_tag_verdict_event_fresh_pair;
CREATE UNIQUE INDEX idx_tag_verdict_event_fresh_pair
    ON tag_verdict_event (query, target, policy_version)
    WHERE verdict_model IS NOT NULL;
ALTER TABLE tag_coverage_event DROP COLUMN fresh;
ALTER TABLE tag_quality_event DROP COLUMN fresh;
ALTER TABLE tag_verdict_event DROP COLUMN fresh;
