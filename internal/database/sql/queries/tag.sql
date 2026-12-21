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

-- name: ListProvisionalTagsWithDocumentCount :many
SELECT page.id, page.name, page.created_at, page.demoted_at, page.demoted_reason,
       page.accepted_at, page.standing_source, page.total,
       lc.document_count,
       -- the hold flags are journal-gated and read false on an unfiltered load; the handler applies
       -- its authoritative hold reads, the same ones the accept precondition checks
       (page.demoted AND NOT page.accepted AND NOT page.no_verdict
        AND page.outcome_class = 'defer'
        AND NOT page.identity_hold AND NOT page.split_hold
        AND NOT page.kept_demoted
        AND page.demoted_reason IS DISTINCT FROM @operator_reason::text
        AND lc.document_count >= @floor::bigint) AS floor_reached
FROM (
    SELECT s.id, s.name, s.created_at, s.demoted_at, s.demoted_reason,
           s.accepted_at, s.standing_source, s.total, s.no_verdict, s.outcome_class,
           s.accepted, s.identity_hold, s.split_hold, s.kept_demoted, s.demoted
    FROM (
        SELECT m.id, m.name, m.created_at, m.demoted_at, m.demoted_reason,
               m.accepted_at, m.standing_source, m.no_verdict, m.outcome_class, m.accepted,
               m.identity_hold, m.split_hold, m.kept_demoted, m.demoted, m.state_match,
               count(*) FILTER (WHERE m.state_match) OVER () AS total
        FROM (
            SELECT v.id, v.name, v.created_at, v.demoted_at, v.demoted_reason,
                   v.accepted_at, v.standing_source, v.kept_demoted,
                   v.no_verdict, v.outcome_class, v.accepted, v.identity_hold, v.split_hold,
                   v.demoted,
                   (@verdict_state::text = ''
                    OR (@verdict_state::text = 'none' AND v.no_verdict)
                    OR (@verdict_state::text <> 'none'
                        AND NOT v.no_verdict
                        AND CASE WHEN v.accepted AND v.outcome_class = 'defer' THEN 'admit'
                                 ELSE v.outcome_class END = @verdict_state::text))
                   -- state values are alternatives, so one matching flag is enough; the accepted class is
                   -- its own state, so the verdict classes exclude an active acceptance
                   AND (coalesce(cardinality(@states::text[]), 0) = 0
                        OR ('no_verdict' = ANY(@states::text[]) AND v.no_verdict)
                        OR ('admitted' = ANY(@states::text[])
                            AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'admit')
                        OR ('deferred' = ANY(@states::text[])
                            AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'defer')
                        OR ('rejected' = ANY(@states::text[])
                            AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'reject')
                        OR ('accepted' = ANY(@states::text[]) AND v.accepted)
                        OR ('identity_pending' = ANY(@states::text[]) AND v.identity_pending)
                        OR ('identity_hold' = ANY(@states::text[]) AND v.identity_hold)
                        OR ('split_hold' = ANY(@states::text[]) AND v.split_hold)
                        OR ('degraded' = ANY(@states::text[])
                            AND v.degraded_unversioned AND NOT v.split_hold)
                        OR ('demoted' = ANY(@states::text[]) AND v.demoted)
                        OR ('floor_reached' = ANY(@states::text[])
                            AND v.demoted AND NOT v.accepted AND NOT v.no_verdict
                            AND v.outcome_class = 'defer'
                            AND NOT v.identity_hold AND NOT v.split_hold
                            AND NOT v.kept_demoted
                            AND v.demoted_reason IS DISTINCT FROM @operator_reason::text
                            AND v.live_count >= @floor::bigint)
                        OR ('needs_decision' = ANY(@states::text[])
                            AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'defer'
                            AND NOT v.demoted AND NOT v.identity_hold AND NOT v.composition_blocks)
                        OR ('unblocked' = ANY(@states::text[])
                            AND ((NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'admit')
                                 OR v.accepted)
                            AND NOT v.identity_pending AND NOT v.identity_hold AND NOT v.split_hold
                            AND NOT v.degraded_unversioned AND NOT v.demoted)) AS state_match
            FROM (
                SELECT t.id, t.name, coalesce(t.created_at, now()) AS created_at,
                       t.demoted_at, t.demoted_reason, t.accepted_at, t.standing_source,
                       qe.pass IS NULL AS no_verdict,
                       coalesce(qe.outcome,
                                CASE WHEN qe.pass THEN 'admit'
                                     WHEN (qe.criteria ->> 'defer')::boolean IS TRUE THEN 'defer'
                                     ELSE 'reject' END) AS outcome_class,
                       t.accepted_at IS NOT NULL AS accepted,
                       flag.identity_pending, flag.identity_hold, flag.split_hold,
                       flag.degraded_unversioned, flag.composition_blocks, flag.demoted,
                       t.kept_demoted_at IS NOT NULL AS kept_demoted,
                       lc.live_count
                FROM provisional_tag_queue t
                LEFT JOIN LATERAL (
                    SELECT e.criteria, e.pass, e.outcome
                    FROM tag_quality_event e
                    WHERE e.tag_name = t.name AND e.policy_version = @policy_version
                    ORDER BY e.verdict_at DESC
                    LIMIT 1
                ) qe ON true
                -- both composition flags read the latest any-version row for the candidate in a single
                -- probe, and the journal_flags gate keeps it out of the unfiltered plan; the coalesces keep
                -- both flag columns non-NULL when the gate is closed
                LEFT JOIN LATERAL (
                    SELECT ce.reason, ce.disposition, ce.reading
                    FROM tag_composition_event ce
                    WHERE @journal_flags::boolean AND ce.candidate = t.name
                    ORDER BY ce.created_at DESC
                    LIMIT 1
                ) comp ON true
                -- the journal flags are read only by the journal-backed state values and by the facet counts;
                -- the journal_flags gate keeps them out of the unfiltered plan and out of all the legacy
                -- verdict-only paths; each probe mirrors the Go helper the matching response pill reads, so a
                -- drift in just one cannot possibly diverge from the other: identity_pending mirrors
                -- PendingTagIdentityCountsByNames, identity_hold reads the same tag_identity_hold_decision
                -- as ListIdentityHeldNamesAnyVersion plus the refusal pairing in IdentityHeldNamesAnyVersion
                -- (latest decision per candidate and kind across rule-set versions), split_hold mirrors
                -- CompositionReview's compositionHolds reasons over the latest current-version row, and
                -- composition_blocks mirrors CompositionActionFor returning a non-empty action, which is what
                -- isBareDeferral tests; a relational keep over the promoted-parts proxy is store-maturity
                -- pending, not a review obligation, so both predicates have to exclude it exactly as
                -- ProxyRelationalKeep does in the Go reads
                LEFT JOIN LATERAL (
                    SELECT
                        CASE WHEN @journal_flags::boolean THEN
                            EXISTS (SELECT 1 FROM tag_identity_event ie
                                    WHERE ie.verdict IS NULL
                                      AND (ie.candidate = t.name OR ie.partner = t.name))
                        ELSE false END AS identity_pending,
                        CASE WHEN @journal_flags::boolean THEN
                            EXISTS (SELECT 1 FROM (
                                        SELECT DISTINCT ON (held.candidate, held.kind)
                                               held.kind, held.verdict, held.anchor
                                        FROM tag_identity_hold_decision held
                                        WHERE held.candidate = t.name
                                          AND held.kind = ANY(@identity_hold_kinds::text[])
                                          AND EXISTS (SELECT 1 FROM tag anchor_tag
                                                      WHERE anchor_tag.name = held.anchor)
                                        ORDER BY held.candidate, held.kind, held.created_at DESC
                                    ) held
                                    WHERE held.kind = 'fold_gate' AND held.verdict = 'rejected'
                                       OR held.kind = 'base_form' AND held.verdict = 'stand')
                        ELSE false END AS identity_hold,
                        CASE WHEN @journal_flags::boolean THEN
                            EXISTS (SELECT 1 FROM (
                                        SELECT ce.reason, ce.reading
                                        FROM tag_composition_event ce
                                        WHERE ce.criteria_version = @split_criteria_version
                                          AND ce.candidate = t.name
                                        ORDER BY ce.created_at DESC
                                        LIMIT 1
                                    ) held
                                    WHERE held.reason = ANY(@composition_hold_reasons::text[])
                                      AND NOT (held.reason = 'relational_keep'
                                               AND coalesce(held.reading ->> 'source', '') = 'proxy'))
                        ELSE false END AS split_hold,
                        coalesce(comp.reason = 'judge_unavailable', false) AS degraded_unversioned,
                        coalesce(comp.disposition = 'drop'
                                 OR (comp.reason = ANY(@composition_hold_reasons::text[])
                                     AND NOT (comp.reason = 'relational_keep'
                                              AND coalesce(comp.reading ->> 'source', '') = 'proxy')),
                                 false) AS composition_blocks,
                        t.demoted_at IS NOT NULL AS demoted
                ) flag ON true
                -- the live count is read only by the floor_reached state arm, so the gate keeps the per-row
                -- aggregate out of every load that does not select that state
                LEFT JOIN LATERAL (
                    SELECT COUNT(*) AS live_count
                    FROM document_tag dt
                    JOIN document d ON d.id = dt.document_id
                    WHERE @needs_live_count::boolean
                      AND dt.tag_id = t.id AND d.deleted_at IS NULL
                ) lc ON true
                WHERE (@name_pattern::text = '' OR t.name ILIKE @name_pattern::text)
                  AND (@subject_matter_state::text = ''
                       OR coalesce(qe.criteria ->> 'subject_matter', 'absent') = @subject_matter_state::text)
                  AND (@dimension_state::text = ''
                       OR coalesce(qe.criteria ->> 'dimension', 'absent') = @dimension_state::text)
                  AND (@person_class::text = ''
                       OR coalesce(qe.criteria ->> 'person_class', 'absent') = @person_class::text)
                  AND (@atomic_state::text = ''
                       OR coalesce(qe.criteria ->> 'atomic', 'absent') = @atomic_state::text)
                  AND (@not_form_genre_state::text = ''
                       OR coalesce(qe.criteria ->> 'not_form_genre', 'absent') = @not_form_genre_state::text)
                  AND (@defer_state::text = ''
                       OR coalesce(qe.criteria ->> 'defer', 'absent') = @defer_state::text)
            ) v
        ) m
    ) s
    -- legacy rows carry no outcome: derive it the same way the ui's verdict outcome does; the pass guard
    -- keeps unjudged tags in the 'none' class; an operator acceptance is durable, so the tag reads as
    -- admitted while it is stamped
    WHERE s.state_match
    -- one boolean parameter cannot be spliced into an ORDER BY, so each direction gets its own key and the
    -- inactive arm collapses to NULL for every row, leaving the active direction to decide the order
    ORDER BY CASE WHEN @oldest_first::boolean THEN s.created_at END ASC,
             CASE WHEN @oldest_first::boolean THEN s.id END ASC,
             CASE WHEN NOT @oldest_first::boolean THEN s.created_at END DESC,
             CASE WHEN NOT @oldest_first::boolean THEN s.id END DESC
    LIMIT @page_limit OFFSET @page_offset
) page
LEFT JOIN LATERAL (
    SELECT COUNT(*) AS document_count
    FROM document_tag dt
    JOIN document d ON d.id = dt.document_id
    WHERE dt.tag_id = page.id AND d.deleted_at IS NULL
) lc ON true
ORDER BY CASE WHEN @oldest_first::boolean THEN page.created_at END ASC,
         CASE WHEN @oldest_first::boolean THEN page.id END ASC,
         CASE WHEN NOT @oldest_first::boolean THEN page.created_at END DESC,
         CASE WHEN NOT @oldest_first::boolean THEN page.id END DESC;

-- counts the provisional queue page total and, when journal flags are requested, the per-state review
-- facet counts; the total filter group must match exactly the list query's state_match predicate, while
-- the facet columns count the name and rubric base set under those same base filters, and read zero when
-- journal flags are off
-- name: CountProvisionalTags :one
SELECT
    count(*) FILTER (WHERE
        (@verdict_state::text = ''
         OR (@verdict_state::text = 'none' AND v.no_verdict)
         OR (@verdict_state::text <> 'none'
             AND NOT v.no_verdict
             AND CASE WHEN v.accepted AND v.outcome_class = 'defer' THEN 'admit'
                      ELSE v.outcome_class END = @verdict_state::text))
        AND (coalesce(cardinality(@states::text[]), 0) = 0
             OR ('no_verdict' = ANY(@states::text[]) AND v.no_verdict)
             OR ('admitted' = ANY(@states::text[])
                 AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'admit')
             OR ('deferred' = ANY(@states::text[])
                 AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'defer')
             OR ('rejected' = ANY(@states::text[])
                 AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'reject')
             OR ('accepted' = ANY(@states::text[]) AND v.accepted)
             OR ('identity_pending' = ANY(@states::text[]) AND v.identity_pending)
             OR ('identity_hold' = ANY(@states::text[]) AND v.identity_hold)
             OR ('split_hold' = ANY(@states::text[]) AND v.split_hold)
             OR ('degraded' = ANY(@states::text[])
                 AND v.degraded_unversioned AND NOT v.split_hold)
             OR ('demoted' = ANY(@states::text[]) AND v.demoted)
             OR ('floor_reached' = ANY(@states::text[])
                 AND v.demoted AND NOT v.accepted AND NOT v.no_verdict
                 AND v.outcome_class = 'defer'
                 AND NOT v.identity_hold AND NOT v.split_hold
                 AND NOT v.kept_demoted
                 AND v.demoted_reason IS DISTINCT FROM @operator_reason::text
                 AND v.live_count >= @floor::bigint)
             OR ('needs_decision' = ANY(@states::text[])
                 AND NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'defer'
                 AND NOT v.demoted AND NOT v.identity_hold AND NOT v.composition_blocks)
             OR ('unblocked' = ANY(@states::text[])
                 AND ((NOT v.no_verdict AND NOT v.accepted AND v.outcome_class = 'admit')
                      OR v.accepted)
                 AND NOT v.identity_pending AND NOT v.identity_hold AND NOT v.split_hold
                 AND NOT v.degraded_unversioned AND NOT v.demoted))) AS total,
    count(*) FILTER (WHERE v.no_verdict) AS no_verdict,
    count(*) FILTER (WHERE NOT v.no_verdict AND NOT v.accepted
                          AND v.outcome_class = 'admit') AS admitted,
    count(*) FILTER (WHERE NOT v.no_verdict AND NOT v.accepted
                          AND v.outcome_class = 'defer') AS deferred,
    count(*) FILTER (WHERE NOT v.no_verdict AND NOT v.accepted
                          AND v.outcome_class = 'reject') AS rejected,
    count(*) FILTER (WHERE v.accepted) AS accepted,
    count(*) FILTER (WHERE v.identity_pending) AS identity_pending,
    count(*) FILTER (WHERE v.identity_hold) AS identity_hold,
    count(*) FILTER (WHERE v.split_hold) AS split_hold,
    count(*) FILTER (WHERE v.degraded_unversioned AND NOT v.split_hold) AS degraded,
    count(*) FILTER (WHERE v.demoted) AS demoted,
    count(*) FILTER (WHERE v.demoted AND NOT v.accepted AND NOT v.no_verdict
                          AND v.outcome_class = 'defer'
                          AND NOT v.identity_hold AND NOT v.split_hold
                          AND NOT v.kept_demoted
                          AND v.demoted_reason IS DISTINCT FROM @operator_reason::text
                          AND v.live_count >= @floor::bigint) AS floor_reached,
    count(*) FILTER (WHERE NOT v.no_verdict AND NOT v.accepted
                          AND v.outcome_class = 'defer'
                          AND NOT v.demoted AND NOT v.identity_hold
                          AND NOT v.composition_blocks) AS needs_decision,
    count(*) FILTER (WHERE ((NOT v.no_verdict AND NOT v.accepted
                             AND v.outcome_class = 'admit') OR v.accepted)
                          AND NOT v.identity_pending AND NOT v.identity_hold
                          AND NOT v.split_hold AND NOT v.degraded_unversioned
                          AND NOT v.demoted) AS unblocked
FROM (
    SELECT qe.pass IS NULL AS no_verdict,
           coalesce(qe.outcome,
                    CASE WHEN qe.pass THEN 'admit'
                         WHEN (qe.criteria ->> 'defer')::boolean IS TRUE THEN 'defer'
                         ELSE 'reject' END) AS outcome_class,
           t.accepted_at IS NOT NULL AS accepted,
           t.demoted_reason,
           flag.identity_pending, flag.identity_hold, flag.split_hold,
           flag.degraded_unversioned, flag.composition_blocks, flag.demoted,
           t.kept_demoted_at IS NOT NULL AS kept_demoted,
           lc.live_count
    FROM provisional_tag_queue t
    LEFT JOIN LATERAL (
        SELECT e.criteria, e.pass, e.outcome
        FROM tag_quality_event e
        WHERE e.tag_name = t.name AND e.policy_version = @policy_version
        ORDER BY e.verdict_at DESC
        LIMIT 1
    ) qe ON true
    -- both composition flags read the latest any-version row for the candidate in a single probe, and
    -- the journal_flags gate keeps that probe out of the unfiltered plan; the coalesces keep both flag
    -- columns non-NULL when the gate is closed
    LEFT JOIN LATERAL (
        SELECT ce.reason, ce.disposition, ce.reading
        FROM tag_composition_event ce
        WHERE @journal_flags::boolean AND ce.candidate = t.name
        ORDER BY ce.created_at DESC
        LIMIT 1
    ) comp ON true
    LEFT JOIN LATERAL (
        SELECT
            CASE WHEN @journal_flags::boolean THEN
                EXISTS (SELECT 1 FROM tag_identity_event ie
                        WHERE ie.verdict IS NULL
                          AND (ie.candidate = t.name OR ie.partner = t.name))
            ELSE false END AS identity_pending,
            CASE WHEN @journal_flags::boolean THEN
                EXISTS (SELECT 1 FROM (
                            SELECT DISTINCT ON (held.candidate, held.kind)
                                   held.kind, held.verdict, held.anchor
                            FROM tag_identity_hold_decision held
                            WHERE held.candidate = t.name
                              AND held.kind = ANY(@identity_hold_kinds::text[])
                              AND EXISTS (SELECT 1 FROM tag anchor_tag
                                          WHERE anchor_tag.name = held.anchor)
                            ORDER BY held.candidate, held.kind, held.created_at DESC
                        ) held
                        WHERE held.kind = 'fold_gate' AND held.verdict = 'rejected'
                           OR held.kind = 'base_form' AND held.verdict = 'stand')
            ELSE false END AS identity_hold,
            CASE WHEN @journal_flags::boolean THEN
                EXISTS (SELECT 1 FROM (
                            SELECT ce.reason, ce.reading
                            FROM tag_composition_event ce
                            WHERE ce.criteria_version = @split_criteria_version
                              AND ce.candidate = t.name
                            ORDER BY ce.created_at DESC
                            LIMIT 1
                        ) held
                        WHERE held.reason = ANY(@composition_hold_reasons::text[])
                          AND NOT (held.reason = 'relational_keep'
                                   AND coalesce(held.reading ->> 'source', '') = 'proxy'))
            ELSE false END AS split_hold,
            coalesce(comp.reason = 'judge_unavailable', false) AS degraded_unversioned,
            coalesce(comp.disposition = 'drop'
                     OR (comp.reason = ANY(@composition_hold_reasons::text[])
                         AND NOT (comp.reason = 'relational_keep'
                                  AND coalesce(comp.reading ->> 'source', '') = 'proxy')),
                     false) AS composition_blocks,
            t.demoted_at IS NOT NULL AS demoted
    ) flag ON true
    -- the live count is read only by the floor-reached total arm and facet, so the gate keeps the per-row
    -- aggregate out of the facets=false badge path; the floor-reached arm requires demotion, so non-demoted
    -- rows read zero and cannot match
    LEFT JOIN LATERAL (
        SELECT COUNT(*) AS live_count
        FROM document_tag dt
        JOIN document d ON d.id = dt.document_id
        WHERE @needs_live_count::boolean
          AND t.demoted_at IS NOT NULL
          AND dt.tag_id = t.id AND d.deleted_at IS NULL
    ) lc ON true
    WHERE (@name_pattern::text = '' OR t.name ILIKE @name_pattern::text)
      AND (@subject_matter_state::text = ''
           OR coalesce(qe.criteria ->> 'subject_matter', 'absent') = @subject_matter_state::text)
      AND (@dimension_state::text = ''
           OR coalesce(qe.criteria ->> 'dimension', 'absent') = @dimension_state::text)
      AND (@person_class::text = ''
           OR coalesce(qe.criteria ->> 'person_class', 'absent') = @person_class::text)
      AND (@atomic_state::text = ''
           OR coalesce(qe.criteria ->> 'atomic', 'absent') = @atomic_state::text)
      AND (@not_form_genre_state::text = ''
           OR coalesce(qe.criteria ->> 'not_form_genre', 'absent') = @not_form_genre_state::text)
      AND (@defer_state::text = ''
           OR coalesce(qe.criteria ->> 'defer', 'absent') = @defer_state::text)
) v;

-- name: CountProvisionalTagsTotal :one
-- the unfiltered provisional queue total for badges: reads the shared provisional_tag_queue base set without
-- the facet aggregates or the per-tag quality-event probe
SELECT COUNT(*)::bigint AS total
FROM provisional_tag_queue;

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
