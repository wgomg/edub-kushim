-- name: ListLiveDocumentsForDuplicateScan :many
SELECT id, document_id, title, md5_checksum, sha512_checksum,
       COALESCE(text_hash, '') AS text_hash,
       COALESCE(text_content, '') AS text_content
FROM document
WHERE deleted_at IS NULL AND text_content IS NOT NULL AND id > @after_id
ORDER BY id
LIMIT @row_limit;

-- name: ListAuthorNamesForDocuments :many
SELECT DISTINCT dp.document_id, p.normalized_name
FROM document_people dp
JOIN people p ON p.id = dp.people_id
JOIN people_type pt ON pt.id = dp.people_type_id
WHERE dp.document_id = ANY(@document_ids::bigint[])
  AND pt.name = 'author'
  AND p.normalized_name IS NOT NULL;

-- name: GetDocumentTextsForDuplicateScan :many
SELECT id, COALESCE(text_content, '') AS text_content
FROM document
WHERE id = ANY(@document_ids::bigint[]) AND deleted_at IS NULL AND text_content IS NOT NULL;

-- name: InsertDocumentDuplicateReview :one
INSERT INTO document_duplicate_review (doc_a_id, doc_b_id, outcome, text_hash_a, text_hash_b)
VALUES (@doc_a_id, @doc_b_id, @outcome, @text_hash_a, @text_hash_b)
RETURNING id;

-- name: DeleteDocumentDuplicateReview :exec
DELETE FROM document_duplicate_review
WHERE id = @review_id;

-- name: LockDocumentDuplicatePair :one
SELECT id
FROM document_duplicate_pair
WHERE doc_a_id = @doc_a_id AND doc_b_id = @doc_b_id
FOR UPDATE;

-- name: ListDecidedDocumentDuplicatePairs :many
SELECT doc_a_id, doc_b_id
FROM decided_document_duplicate_pair
WHERE doc_a_id = ANY(@doc_a_ids::bigint[])
  AND doc_b_id = ANY(@doc_b_ids::bigint[]);

-- name: GetDecidedDocumentDuplicatePair :one
SELECT doc_a_id, doc_b_id
FROM decided_document_duplicate_pair
WHERE doc_a_id = @doc_a_id AND doc_b_id = @doc_b_id;

-- name: GetOpenDocumentDuplicatePair :one
SELECT o.id, o.doc_a_id, o.doc_b_id,
       da.document_id AS doc_a_uuid, db.document_id AS doc_b_uuid,
       COALESCE(da.text_hash, '') AS text_hash_a, COALESCE(db.text_hash, '') AS text_hash_b
FROM open_document_duplicate_pair o
JOIN document da ON da.id = o.doc_a_id
JOIN document db ON db.id = o.doc_b_id
WHERE o.doc_a_id = @doc_a_id AND o.doc_b_id = @doc_b_id;

-- name: ListOpenDocumentDuplicatePairs :many
SELECT o.id, o.doc_a_id, o.doc_b_id,
       da.document_id AS doc_a_uuid, da.title AS doc_a_title, da.char_count AS doc_a_char_count,
       db.document_id AS doc_b_uuid, db.title AS doc_b_title, db.char_count AS doc_b_char_count,
       o.jaccard, o.containment, o.title_jaccard, o.author_jaccard,
       o.same_md5, o.same_sha512, o.same_text_hash, o.detector_fingerprint,
       o.first_seen_at, o.last_seen_at
FROM open_document_duplicate_pair o
JOIN document da ON da.id = o.doc_a_id
JOIN document db ON db.id = o.doc_b_id
WHERE (@title_pattern::text = '' OR da.title ILIKE @title_pattern::text OR db.title ILIKE @title_pattern::text)
  AND o.jaccard >= @min_jaccard::double precision
ORDER BY o.jaccard DESC, o.id ASC
LIMIT @limit_count OFFSET @offset_count;

-- name: CountOpenDocumentDuplicatePairs :one
SELECT COUNT(*)::bigint AS total
FROM open_document_duplicate_pair o
JOIN document da ON da.id = o.doc_a_id
JOIN document db ON db.id = o.doc_b_id
WHERE (@title_pattern::text = '' OR da.title ILIKE @title_pattern::text OR db.title ILIKE @title_pattern::text)
  AND o.jaccard >= @min_jaccard::double precision;
