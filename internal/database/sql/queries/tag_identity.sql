-- name: InsertTagAlias :execrows
INSERT INTO tag_alias (alias_name, canonical_tag_id, rule_set_version)
VALUES ($1, $2, $3)
ON CONFLICT (alias_name) DO NOTHING;

-- name: GetTagAliasByName :one
SELECT * FROM tag_alias WHERE alias_name = $1;

-- name: ListTagAliasesByCanonicalIDs :many
SELECT * FROM tag_alias
WHERE canonical_tag_id = ANY(@tag_ids::bigint[])
ORDER BY alias_name;

-- name: DeleteTagAliasByName :execrows
DELETE FROM tag_alias WHERE alias_name = $1;

-- name: ResolveTagAliasNames :many
SELECT ta.alias_name, t.name AS canonical_name
FROM tag_alias ta
JOIN tag t ON t.id = ta.canonical_tag_id
WHERE ta.alias_name = ANY(@names::text[]);

-- name: RetargetTagAliases :execrows
UPDATE tag_alias SET canonical_tag_id = @new_tag_id WHERE canonical_tag_id = @old_tag_id;

-- name: InsertTagIdentityEvent :execrows
INSERT INTO tag_identity_event (kind, candidate, partner, criteria, verdict, model, rule_set_version)
VALUES (@kind, @candidate, @partner, @criteria, @verdict, @model, @rule_set_version)
ON CONFLICT (kind, candidate, COALESCE(partner, ''), rule_set_version) WHERE verdict IS NULL DO NOTHING;

-- name: LatestTagIdentityEventsForCandidates :many
SELECT DISTINCT ON (kind, candidate, COALESCE(partner, ''))
       id, kind, candidate, partner, criteria, verdict, model, rule_set_version, created_at
FROM tag_identity_event
WHERE rule_set_version = @rule_set_version
  AND verdict IS NOT NULL
  AND candidate = ANY(@candidates::text[])
ORDER BY kind, candidate, COALESCE(partner, ''), created_at DESC;

-- ListIdentityHeldNames compares the anchor by direct equality, not the house-form key: both sides are
-- normalized word forms at their write boundaries, and house form only rewrites ordinals and roman numerals,
-- which this class lacks. The effective decision and the operator-separation precedence live in the
-- tag_identity_hold_decision view, which the queue's identity_hold flag reads too.
-- name: ListIdentityHeldNames :many
SELECT held.candidate, held.kind, held.verdict, held.anchor, held.fold_class
FROM tag_identity_hold_decision held
WHERE held.rule_set_version = @rule_set_version
  AND held.kind = ANY(@kinds::text[])
  AND held.candidate = ANY(@candidates::text[])
  AND EXISTS (SELECT 1 FROM tag t WHERE t.name = held.anchor)
ORDER BY held.candidate, held.kind, held.created_at DESC;

-- ListIdentityHeldNamesAnyVersion is the stamp-agnostic companion of ListIdentityHeldNames: it carries
-- no rule-set filter and takes the latest decision of record per candidate and kind across every stamp,
-- so a version bump cannot release a hold. A newer same-kind verdict supersedes an older refusal, and
-- the view's operator-separation precedence keeps a separated pair cleared across all versions.
-- name: ListIdentityHeldNamesAnyVersion :many
SELECT DISTINCT ON (held.candidate, held.kind)
       held.candidate, held.kind, held.verdict, held.anchor, held.fold_class
FROM tag_identity_hold_decision held
WHERE held.kind = ANY(@kinds::text[])
  AND held.candidate = ANY(@candidates::text[])
  AND EXISTS (SELECT 1 FROM tag t WHERE t.name = held.anchor)
ORDER BY held.candidate, held.kind, held.created_at DESC;

-- name: ListPendingTagIdentityEvents :many
SELECT * FROM tag_identity_event
WHERE verdict IS NULL
ORDER BY created_at
LIMIT @page_limit OFFSET @page_offset;

-- name: CountPendingTagIdentityEvents :one
SELECT COUNT(*) FROM tag_identity_event WHERE verdict IS NULL;

-- name: ResolveTagIdentityEvent :execrows
UPDATE tag_identity_event
SET verdict = @verdict,
    model = @model,
    criteria = @criteria
WHERE id = @id AND verdict IS NULL;

-- name: PendingTagIdentityCountsByNames :many
SELECT name, COUNT(*) AS pending_count
FROM (
    SELECT candidate AS name FROM tag_identity_event WHERE verdict IS NULL AND candidate = ANY(@names::text[])
    UNION ALL
    SELECT partner AS name FROM tag_identity_event WHERE verdict IS NULL AND partner = ANY(@names::text[])
) pending
GROUP BY name;

-- LatestRelationGatesForCandidates returns the newest resolved relation-gate verdict per candidate under
-- the gate's own rule-set stamp; the anchor is the proposed fold the gate judged.
-- name: LatestRelationGatesForCandidates :many
SELECT DISTINCT ON (candidate) candidate, verdict, (criteria ->> 'proposed_fold')::text AS anchor
FROM tag_identity_event
WHERE kind = 'relation_gate'
  AND rule_set_version = @relation_rule_set_version
  AND verdict IS NOT NULL
  AND candidate = ANY(@candidates::text[])
ORDER BY candidate, created_at DESC;

-- LatestSameIntentPairsForNames returns, per looked-up name, the newest decided same_intent pair from either
-- journal orientation, with the pair's recorded relation, canonical direction and the other side of the pair.
-- name: LatestSameIntentPairsForNames :many
SELECT DISTINCT ON (name)
       name, candidate, partner, other, relation, canonical
FROM (
    SELECT candidate AS name, candidate, partner, partner AS other,
           COALESCE(criteria ->> 'relation', '')::text AS relation,
           COALESCE(criteria ->> 'canonical', '')::text AS canonical,
           created_at
    FROM tag_identity_event ie
    WHERE ie.kind = 'same_intent'
      AND ie.rule_set_version = @rule_set_version
      AND ie.verdict IS NOT NULL
      AND ie.candidate = ANY(@names::text[])
    UNION ALL
    SELECT ie.partner AS name, ie.candidate, ie.partner, ie.candidate AS other,
           COALESCE(ie.criteria ->> 'relation', '')::text,
           COALESCE(ie.criteria ->> 'canonical', '')::text,
           ie.created_at
    FROM tag_identity_event ie
    WHERE ie.kind = 'same_intent'
      AND ie.rule_set_version = @rule_set_version
      AND ie.verdict IS NOT NULL
      AND ie.partner = ANY(@names::text[])
) pairs
ORDER BY name, created_at DESC;
