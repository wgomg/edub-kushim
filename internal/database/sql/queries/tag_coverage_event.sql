-- name: InsertTagCoverageEvent :execrows
INSERT INTO tag_coverage_event
    (document_id, tag_name, class, source, verdict, verdict_model, text_hash,
     criteria_version, action, provisional, rule_set_version, fresh)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (document_id, tag_name, text_hash, criteria_version) WHERE fresh DO NOTHING;

-- name: InsertTagCoverageAction :exec
INSERT INTO tag_coverage_event
    (document_id, tag_name, class, source, verdict, verdict_model, text_hash,
     criteria_version, action, review_outcome, provisional, rule_set_version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12);

-- name: LatestTagCoverageReviewOutcome :one
SELECT review_outcome, text_hash
FROM tag_coverage_event
WHERE document_id = @document_id
  AND tag_name = @tag_name
  AND review_outcome IS NOT NULL
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: LatestTagCoverageVerdict :one
SELECT verdict, verdict_model, class, provisional, text_hash, review_outcome
FROM tag_coverage_event
WHERE document_id = @document_id
  AND tag_name = @tag_name
  AND text_hash = @text_hash
  AND criteria_version = @criteria_version
  AND fresh
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: LatestTagCoverageEventForPair :one
SELECT text_hash, criteria_version, source, class
FROM tag_coverage_event
WHERE document_id = @document_id
  AND tag_name = @tag_name
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: PendingCoverageNamesForDocuments :many
SELECT document_id, tag_name
FROM tag_coverage_event
WHERE document_id = ANY(@document_ids::bigint[])
  AND class = 'pending_coverage';

-- name: InsertTagCoverageEventsBulk :execrows
INSERT INTO tag_coverage_event
    (document_id, tag_name, class, source, verdict, verdict_model, text_hash,
     criteria_version, action, provisional, rule_set_version)
SELECT d.document_id, n.tag_name, @class, @source, '{}'::jsonb, NULL, '',
       @criteria_version, @action, false, @rule_set_version
FROM unnest(@document_ids::bigint[]) WITH ORDINALITY AS d(document_id, ord)
JOIN unnest(@tag_names::text[]) WITH ORDINALITY AS n(tag_name, ord) USING (ord)
ON CONFLICT DO NOTHING;

-- name: ListOpenCoverageFlagOrder :many
-- the @last_created_at/@last_id cursor must be the previous batch's last row; batches must be read in
-- order, and a NULL cursor restarts from the newest flag.
SELECT id, document_id, created_at
FROM open_coverage_flag
WHERE (@name_pattern::text = '' OR tag_name ILIKE @name_pattern::text)
  AND (@class_filter::text = '' OR class = @class_filter::text)
  AND (@source_filter::text = '' OR source = @source_filter::text)
  AND (sqlc.narg('last_created_at')::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg('last_created_at')::timestamptz, sqlc.narg('last_id')::bigint))
ORDER BY created_at DESC, id DESC
LIMIT @row_limit;

-- name: ListOpenTagCoverageFlagsForDocuments :many
SELECT id, document_id, tag_name, class, source, created_at
FROM open_coverage_flag
WHERE document_id = ANY(@document_ids::bigint[])
  AND (@name_pattern::text = '' OR tag_name ILIKE @name_pattern::text)
  AND (@class_filter::text = '' OR class = @class_filter::text)
  AND (@source_filter::text = '' OR source = @source_filter::text)
ORDER BY created_at DESC, id DESC;

-- name: CountOpenCoverageTotals :one
SELECT COUNT(*) AS flag_count, COUNT(DISTINCT document_id) AS document_count
FROM open_coverage_flag
WHERE (@name_pattern::text = '' OR tag_name ILIKE @name_pattern::text)
  AND (@class_filter::text = '' OR class = @class_filter::text)
  AND (@source_filter::text = '' OR source = @source_filter::text);
