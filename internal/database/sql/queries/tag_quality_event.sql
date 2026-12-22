-- name: InsertTagQualityEvent :execrows
INSERT INTO tag_quality_event
    (document_id, tag_name, criteria, pass, outcome, verdict_model, policy_version, fresh)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (tag_name, policy_version) WHERE fresh DO NOTHING;

-- name: LatestTagQualityEventsForNames :many
SELECT DISTINCT ON (e.tag_name)
       e.tag_name, e.criteria, e.pass, e.outcome, e.verdict_model, e.policy_version, e.verdict_at,
       (MIN(e.verdict_at) OVER (PARTITION BY e.tag_name))::timestamptz AS first_verdict_at
FROM tag_quality_event e
WHERE e.policy_version = @policy_version
  AND e.tag_name = ANY(@tag_names::text[])
ORDER BY e.tag_name, e.verdict_at DESC;

-- name: LatestQualityEventsAnyVersionForNames :many
SELECT DISTINCT ON (e.tag_name) e.tag_name, e.criteria
FROM tag_quality_event e
WHERE e.tag_name = ANY(@tag_names::text[])
ORDER BY e.tag_name, e.verdict_at DESC;

-- name: KBNotSubjectRetireCandidates :many
-- one keyset page of the kb retire gate's fact rows: the kb-origin tags no operator decision protects, each
-- with the latest rubric answers recorded under any policy version; the pinned Go rule reads the answers
-- and decides whether the value is due for retirement, so the query carries no criteria arms and the gate
-- walks the candidates in id order until it finds one
SELECT t.id, t.name, latest.criteria
FROM tag t
JOIN LATERAL (
    SELECT e.criteria
    FROM tag_quality_event e
    WHERE e.tag_name = t.name
    ORDER BY e.verdict_at DESC
    LIMIT 1
) latest ON true
WHERE t.origin = @origin::text
  AND t.accepted_at IS NULL
  AND t.standing_source <> @operator_standing::text
  AND t.id > @after_id::bigint
ORDER BY t.id
LIMIT @page_limit::bigint;

-- name: DeleteQualityEventsByName :execrows
DELETE FROM tag_quality_event
WHERE tag_name = ANY(@names::text[]);
