-- name: GetTag :one
SELECT * FROM tag WHERE id = $1;

-- name: GetTagForUpdate :one
SELECT * FROM tag WHERE id = $1 FOR UPDATE;

-- name: GetTagForUpdateByName :one
SELECT * FROM tag WHERE name = $1 FOR UPDATE;

-- name: GetTagByName :one
SELECT * FROM tag WHERE name = $1;

-- name: ListTagIDsByNames :many
SELECT id, name FROM tag WHERE name = ANY(@names::text[]);

-- name: ListTags :many
SELECT * FROM tag ORDER BY created_at DESC LIMIT $1 OFFSET $2;

-- name: ListAllTags :many
SELECT * FROM tag ORDER BY created_at DESC;

-- name: ListPromotedTagNames :many
SELECT name FROM tag
WHERE promoted_at IS NOT NULL
ORDER BY created_at DESC;

-- name: ListStoreTagKeys :many
SELECT name AS key FROM tag
UNION
SELECT alias_name AS key FROM tag_alias;

-- name: CreateTagWithOrigin :one
INSERT INTO tag (name, origin)
VALUES (@name, @origin)
ON CONFLICT (name) DO NOTHING
RETURNING id;

-- name: UpdateTag :exec
UPDATE tag SET
    name = $1,
    modified_at = now()
WHERE id = $2;

-- name: PromoteTags :execrows
UPDATE tag SET
    promoted_at = now(),
    demoted_at = NULL,
    demoted_reason = NULL,
    accepted_at = NULL,
    kept_demoted_at = NULL,
    standing_source = @standing_source::text,
    modified_at = now()
WHERE id = ANY(@tag_ids::bigint[])
  AND promoted_at IS NULL;

-- name: DemoteTags :execrows
UPDATE tag SET
    promoted_at = NULL,
    demoted_at = now(),
    demoted_reason = @reason::text,
    standing_source = 'auto',
    modified_at = now()
WHERE id = ANY(@tag_ids::bigint[])
  AND promoted_at IS NOT NULL
  AND NOT seeded;

-- name: AcceptTag :exec
UPDATE tag SET accepted_at = now(), kept_demoted_at = NULL
WHERE id = $1
  AND promoted_at IS NULL;

-- name: KeepDemotedTag :exec
UPDATE tag SET kept_demoted_at = now(), modified_at = now()
WHERE id = $1
  AND promoted_at IS NULL
  AND demoted_at IS NOT NULL
  AND accepted_at IS NULL
  AND kept_demoted_at IS NULL;

-- name: ListPromotedTagsForDemotion :many
SELECT id, name, promoted_at, created_at, standing_source FROM tag
WHERE promoted_at IS NOT NULL
  AND NOT seeded
ORDER BY promoted_at;

-- name: CountTags :one
SELECT COUNT(*) FROM tag;

-- name: CountTagsByName :one
SELECT COUNT(*) FROM tag t
WHERE (t.name ILIKE $1
    OR EXISTS (SELECT 1 FROM tag_alias ta WHERE ta.canonical_tag_id = t.id AND ta.alias_name ILIKE $1));

-- name: SearchTagsByName :many
SELECT * FROM tag WHERE name ILIKE $1 ORDER BY name ASC LIMIT $2 OFFSET $3;

-- name: ListAllTagsWithDocumentCount :many
SELECT t.*, COUNT(dt.document_id) AS document_count
FROM tag t
LEFT JOIN document_tag dt ON t.id = dt.tag_id
GROUP BY t.id
ORDER BY t.created_at DESC;

-- name: ListTagsWithDocumentCount :many
SELECT t.*, (SELECT COUNT(*) FROM document_tag dt WHERE dt.tag_id = t.id) AS document_count
FROM tag t
JOIN (
    SELECT id FROM tag ORDER BY created_at DESC LIMIT $1 OFFSET $2
) page ON page.id = t.id
ORDER BY t.created_at DESC;

-- name: SearchTagsByNameWithDocumentCount :many
SELECT t.*, (SELECT COUNT(*) FROM document_tag dt WHERE dt.tag_id = t.id) AS document_count
FROM tag t
JOIN (
    SELECT t.id FROM tag t
    WHERE (t.name ILIKE $1
        OR EXISTS (SELECT 1 FROM tag_alias ta WHERE ta.canonical_tag_id = t.id AND ta.alias_name ILIKE $1))
    ORDER BY t.name ASC LIMIT $2 OFFSET $3
) page ON page.id = t.id
ORDER BY t.name ASC;

-- name: DeleteTag :exec
DELETE FROM tag WHERE id = $1;

-- name: MarkOrphanTags :execrows
UPDATE tag t SET orphaned_since = now()
WHERE t.orphaned_since IS NULL
  AND NOT t.seeded
  AND NOT EXISTS (
      SELECT 1 FROM document_tag dt
      JOIN document d ON d.id = dt.document_id
      WHERE dt.tag_id = t.id AND d.deleted_at IS NULL
  );

-- name: ClearOrphanTagMarks :execrows
UPDATE tag t SET orphaned_since = NULL
WHERE t.orphaned_since IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM document_tag dt
      JOIN document d ON d.id = dt.document_id
      WHERE dt.tag_id = t.id AND d.deleted_at IS NULL
  );

-- name: ClearOrphanTagMarksByTagIDs :exec
UPDATE tag SET orphaned_since = NULL
WHERE id = ANY(@tag_ids::bigint[])
  AND orphaned_since IS NOT NULL;

-- name: ListProvisionalTagFacts :many
-- the provisional queue's stored facts in queue order: the base set, the latest verdict row under the
-- policy version and the gated live mass; every classification the queue serves (outcome class, holds,
-- states, facets) is derived from these facts by the Go classifier, so the query carries no rule predicates.
-- page_limit 0 returns the whole base set; a positive limit/offset slices an unfiltered page in SQL, where
-- no Go rule filter can drop rows
SELECT t.id, t.name, coalesce(t.created_at, now()) AS created_at,
       t.demoted_at, t.demoted_reason, t.accepted_at, t.standing_source,
       t.kept_demoted_at,
       coalesce(qe.criteria, '{}'::jsonb) AS criteria, coalesce(qe.pass, false) AS pass,
       (qe.pass IS NULL)::boolean AS no_verdict,
       live.live_count
FROM provisional_tag_queue t
LEFT JOIN LATERAL (
    SELECT e.criteria, e.pass
    FROM tag_quality_event e
    WHERE e.tag_name = t.name AND e.policy_version = @policy_version
    ORDER BY e.verdict_at DESC
    LIMIT 1
) qe ON true
/* the live mass is read only when the caller needs it (the floor-reached state and facet), so the gate
   keeps the per-row aggregate out of the unfiltered and verdict-only plans */
LEFT JOIN LATERAL (
    SELECT COUNT(*) AS live_count
    FROM document_tag dt
    JOIN document d ON d.id = dt.document_id
    WHERE @needs_live_count::boolean
      AND dt.tag_id = t.id AND d.deleted_at IS NULL
) live ON true
WHERE (@name_pattern::text = '' OR t.name ILIKE @name_pattern::text)
ORDER BY CASE WHEN @oldest_first::boolean THEN coalesce(t.created_at, now()) END ASC,
         CASE WHEN @oldest_first::boolean THEN t.id END ASC,
         CASE WHEN NOT @oldest_first::boolean THEN coalesce(t.created_at, now()) END DESC,
         CASE WHEN NOT @oldest_first::boolean THEN t.id END DESC
LIMIT NULLIF(@page_limit::bigint, 0) OFFSET @page_offset::bigint;

-- name: DocumentCountsForTagIDs :many
-- live document counts for a page of tag ids: the provisional queue aggregates counts only for the page
-- rows it returns instead of every row of the queue
SELECT dt.tag_id, COUNT(*)::bigint AS document_count
FROM document_tag dt
JOIN document d ON d.id = dt.document_id
WHERE dt.tag_id = ANY(@tag_ids::bigint[])
  AND d.deleted_at IS NULL
GROUP BY dt.tag_id;

-- name: CountProvisionalTagsMatching :one
-- the provisional queue total narrowed only by the SQL name pattern: the badge read passes an empty
-- pattern for the unfiltered queue size, and the unfiltered list page uses the same count as its total
SELECT COUNT(*)::bigint AS total
FROM provisional_tag_queue t
WHERE (@name_pattern::text = '' OR t.name ILIKE @name_pattern::text);

-- name: ListProvisionalTagsOlderThan :many
-- Demoted rows skip the age gate: the grace lets newborn candidates accumulate recurrence evidence before
-- the sweep re-checks them, and a demoted value already held standing. Operator demotions and rows an
-- operator kept demoted stay out of the automatic promotion worklist.
SELECT t.id, t.name, t.created_at, t.accepted_at, t.demoted_at FROM tag t
WHERE t.promoted_at IS NULL
  AND t.demoted_reason IS DISTINCT FROM @operator_reason::text
  AND t.kept_demoted_at IS NULL
  AND (t.created_at < @cutoff::timestamptz
       OR t.demoted_at IS NOT NULL)
ORDER BY t.created_at;

-- name: ListTagsByOrigin :many
SELECT id, name, promoted_at, accepted_at, standing_source, origin FROM tag
WHERE origin = @origin::text
ORDER BY id;

-- name: FirstDocumentIDForTag :one
SELECT dt.document_id FROM document_tag dt
JOIN document d ON d.id = dt.document_id
WHERE dt.tag_id = $1 AND d.deleted_at IS NULL
ORDER BY dt.document_id
LIMIT 1;

-- name: ListOrphanTags :many
SELECT t.name FROM tag t
WHERE t.orphaned_since IS NOT NULL
  AND t.orphaned_since < @orphaned_before::timestamptz
  AND NOT t.seeded
  AND NOT EXISTS (
      SELECT 1 FROM document_tag dt
      JOIN document d ON d.id = dt.document_id
      WHERE dt.tag_id = t.id AND d.deleted_at IS NULL
  )
ORDER BY t.name;

-- name: DeleteOrphanTags :many
DELETE FROM tag t
WHERE t.orphaned_since IS NOT NULL
  AND t.orphaned_since < @orphaned_before::timestamptz
  AND NOT t.seeded
  AND NOT EXISTS (
      SELECT 1 FROM document_tag dt
      JOIN document d ON d.id = dt.document_id
      WHERE dt.tag_id = t.id AND d.deleted_at IS NULL
  )
RETURNING t.name;

-- name: ListRetentionCandidates :many
SELECT t.id, t.name, t.created_at
FROM tag t
WHERE t.promoted_at IS NULL
  AND NOT t.seeded
  AND t.accepted_at IS NULL
  AND t.standing_source <> 'operator'
  AND t.created_at < @cutoff::timestamptz
  AND NOT EXISTS (SELECT 1 FROM tag_alias ta WHERE ta.canonical_tag_id = t.id)
ORDER BY t.created_at;

-- name: DeleteRetentionTags :many
DELETE FROM tag t
WHERE t.id = ANY(@tag_ids::bigint[])
  AND NOT t.seeded
  AND t.promoted_at IS NULL
  AND t.accepted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM tag_alias ta WHERE ta.canonical_tag_id = t.id)
RETURNING t.name;

-- name: ListVerdictDemotedTagsForUpdate :many
SELECT id, name FROM tag
WHERE promoted_at IS NULL
  AND demoted_at IS NOT NULL
  AND NOT seeded
  AND demoted_reason = ANY(@reasons::text[])
ORDER BY demoted_at
LIMIT @max_rows
FOR UPDATE;

-- name: CountVerdictDemotedTags :one
SELECT COUNT(*) FROM tag
WHERE promoted_at IS NULL
  AND demoted_at IS NOT NULL
  AND NOT seeded
  AND demoted_reason = ANY(@reasons::text[]);

-- name: ClearDemotionStamps :execrows
UPDATE tag SET demoted_at = NULL, demoted_reason = NULL, kept_demoted_at = NULL,
    modified_at = now()
WHERE id = ANY(@tag_ids::bigint[])
  AND promoted_at IS NULL
  AND demoted_reason = ANY(@reasons::text[]);

-- name: DeleteCurrentQualityVerdicts :execrows
DELETE FROM tag_quality_event
WHERE tag_name = ANY(@names::text[])
  AND policy_version = @policy_version::text;

-- name: DeleteCurrentCompositionJudgments :execrows
DELETE FROM tag_composition_event
WHERE candidate = ANY(@candidates::text[])
  AND criteria_version = @criteria_version::text
  AND reason NOT IN ('operator', 'operator_keep');

-- the reconcile opening gate's probes: each answers whether its arm's work set is non-empty, mirroring the
-- arm query beside it, so a signal-clear pass can report zero work without building the store view

-- name: ListStoredCompoundCandidates :many
SELECT name, promoted_at, standing_source FROM tag
WHERE NOT seeded
ORDER BY name;

-- name: OrphanTagProbe :one
SELECT EXISTS (
    SELECT 1 FROM tag t
    WHERE t.orphaned_since IS NOT NULL
      AND t.orphaned_since < @orphaned_before::timestamptz
      AND NOT t.seeded
      AND NOT EXISTS (
          SELECT 1 FROM document_tag dt
          JOIN document d ON d.id = dt.document_id
          WHERE dt.tag_id = t.id AND d.deleted_at IS NULL
      )
);

-- name: RetentionTagProbe :one
SELECT EXISTS (
    SELECT 1 FROM tag t
    WHERE t.promoted_at IS NULL
      AND NOT t.seeded
      AND t.accepted_at IS NULL
      AND t.standing_source <> 'operator'
      AND t.created_at < @cutoff::timestamptz
      AND NOT EXISTS (SELECT 1 FROM tag_alias ta WHERE ta.canonical_tag_id = t.id)
);

-- name: ProvisionalTagProbe :one
SELECT EXISTS (
    SELECT 1 FROM tag t
    WHERE t.promoted_at IS NULL
      AND t.demoted_reason IS DISTINCT FROM @operator_reason::text
      AND t.kept_demoted_at IS NULL
      AND (t.created_at < @cutoff::timestamptz
           OR t.demoted_at IS NOT NULL)
);

-- name: PromotedTagMassDecayProbe :one
SELECT EXISTS (
    SELECT 1 FROM tag t
    WHERE t.promoted_at IS NOT NULL
      AND NOT t.seeded
      AND (sqlc.narg('demoted_before')::timestamptz IS NULL
           OR coalesce(t.created_at, now()) <= sqlc.narg('demoted_before')::timestamptz)
      AND (SELECT COUNT(*)
           FROM document_tag dt
           JOIN document d ON d.id = dt.document_id
           WHERE dt.tag_id = t.id AND d.deleted_at IS NULL) < @floor::bigint
);

-- name: PromotedTagRejudgeProbe :one
SELECT EXISTS (
    SELECT 1 FROM tag t
    WHERE t.promoted_at IS NOT NULL
      AND NOT t.seeded
      AND NOT EXISTS (
          SELECT 1 FROM tag_quality_event e
          WHERE e.tag_name = t.name AND e.policy_version = @policy_version::text
      )
);

-- name: ListProvisionalTagsWithoutPairEvidence :many
SELECT t.name
FROM tag t
WHERE t.promoted_at IS NULL
  AND t.demoted_at IS NULL
  AND t.accepted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM tag_identity_event e
      WHERE e.candidate = t.name
        AND e.kind = 'same_intent'
  )
ORDER BY coalesce(t.created_at, now())
LIMIT @max_names::int;
