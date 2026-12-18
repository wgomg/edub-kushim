-- +goose Up
-- the open coverage flags: each pair's latest event is a flag or proposal still awaiting review. Every
-- coverage review query filters this view, so the open predicate and the latest-event rule live in one
-- place and paging, totals and card contents cannot drift apart.
CREATE VIEW open_coverage_flag AS
SELECT e.id, e.document_id, e.tag_name, e.class, e.source, e.created_at
FROM tag_coverage_event e
WHERE e.action IN ('flag', 'proposal')
  AND e.review_outcome IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM tag_coverage_event newer
      WHERE newer.document_id = e.document_id
        AND newer.tag_name = e.tag_name
        AND newer.id > e.id
  );

-- +goose Down
DROP VIEW IF EXISTS open_coverage_flag;
