-- +goose Up
-- the provisional review queue's base set: unpromoted tags that still have at least one tagged document.
-- the list query, the paged/facet counts and the dashboard badge all read this view, so the queue's
-- membership rule has a single definition and the three surfaces cannot drift apart
CREATE VIEW provisional_tag_queue AS
SELECT t.id, t.name, t.created_at, t.accepted_at, t.demoted_at, t.demoted_reason,
       t.kept_demoted_at, t.standing_source
FROM tag t
WHERE t.promoted_at IS NULL
  AND EXISTS (SELECT 1 FROM document_tag dt WHERE dt.tag_id = t.id);

-- +goose Down
DROP VIEW IF EXISTS provisional_tag_queue;
