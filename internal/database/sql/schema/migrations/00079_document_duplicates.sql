-- +goose Up
ALTER TYPE task_type ADD VALUE 'dupscan';

-- scored candidate duplicate pairs: canonical ordering keeps one row per unordered pair, and the upsert
-- refreshes the signals and the detector fingerprint while first_seen_at keeps the first observation.
CREATE TABLE document_duplicate_pair (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    doc_a_id BIGINT NOT NULL REFERENCES document(id) ON DELETE CASCADE,
    doc_b_id BIGINT NOT NULL REFERENCES document(id) ON DELETE CASCADE,
    jaccard DOUBLE PRECISION NOT NULL,
    containment DOUBLE PRECISION NOT NULL,
    title_jaccard DOUBLE PRECISION NOT NULL,
    author_jaccard DOUBLE PRECISION,
    same_md5 BOOLEAN NOT NULL DEFAULT FALSE,
    same_sha512 BOOLEAN NOT NULL DEFAULT FALSE,
    same_text_hash BOOLEAN NOT NULL DEFAULT FALSE,
    detector_fingerprint TEXT NOT NULL,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT document_duplicate_pair_order CHECK (doc_a_id < doc_b_id),
    CONSTRAINT document_duplicate_pair_unique UNIQUE (doc_a_id, doc_b_id)
);

CREATE INDEX idx_document_duplicate_pair_jaccard ON document_duplicate_pair (jaccard DESC, id);

-- operator review decisions: sticky per pair, guarded by both documents' text hashes at decision time so a
-- text change re-opens the pair for review.
CREATE TABLE document_duplicate_review (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    doc_a_id BIGINT NOT NULL REFERENCES document(id) ON DELETE CASCADE,
    doc_b_id BIGINT NOT NULL REFERENCES document(id) ON DELETE CASCADE,
    outcome TEXT NOT NULL CHECK (outcome IN ('kept_a', 'kept_b', 'not_duplicate')),
    text_hash_a TEXT NOT NULL DEFAULT '',
    text_hash_b TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT document_duplicate_review_order CHECK (doc_a_id < doc_b_id)
);

CREATE INDEX idx_document_duplicate_review_pair
    ON document_duplicate_review (doc_a_id, doc_b_id, created_at DESC, id DESC);

-- the latest review per pair: the DISTINCT ON projection reads the review table once, so the views below
-- never run a correlated subquery per pair row.
CREATE VIEW document_duplicate_latest_review AS
SELECT DISTINCT ON (doc_a_id, doc_b_id)
       doc_a_id, doc_b_id, outcome, text_hash_a, text_hash_b, created_at
FROM document_duplicate_review
ORDER BY doc_a_id, doc_b_id, created_at DESC, id DESC;

-- decided pairs: the pair's latest review was recorded against both documents' current text hashes, so
-- the decision holds until either document's extracted text changes. This view is the single definition
-- of that rule; the open view, the scan's skip check and the review conflict classification all read it.
CREATE VIEW decided_document_duplicate_pair AS
SELECT p.doc_a_id, p.doc_b_id
FROM document_duplicate_pair p
JOIN document da ON da.id = p.doc_a_id
JOIN document db ON db.id = p.doc_b_id
JOIN document_duplicate_latest_review r
  ON r.doc_a_id = p.doc_a_id AND r.doc_b_id = p.doc_b_id
WHERE r.text_hash_a = COALESCE(da.text_hash, '')
  AND r.text_hash_b = COALESCE(db.text_hash, '');

-- the open duplicate pairs: both documents live and the pair not decided at the documents' current text
-- hashes. Every open-queue query reads this view, so paging, totals and review candidate checks cannot
-- drift apart.
CREATE VIEW open_document_duplicate_pair AS
SELECT p.id, p.doc_a_id, p.doc_b_id, p.jaccard, p.containment, p.title_jaccard, p.author_jaccard,
       p.same_md5, p.same_sha512, p.same_text_hash, p.detector_fingerprint,
       p.first_seen_at, p.last_seen_at
FROM document_duplicate_pair p
JOIN document da ON da.id = p.doc_a_id AND da.deleted_at IS NULL
JOIN document db ON db.id = p.doc_b_id AND db.deleted_at IS NULL
WHERE NOT EXISTS (
    SELECT 1
    FROM decided_document_duplicate_pair d
    WHERE d.doc_a_id = p.doc_a_id AND d.doc_b_id = p.doc_b_id
);

-- +goose Down
DROP VIEW IF EXISTS open_document_duplicate_pair;
DROP VIEW IF EXISTS decided_document_duplicate_pair;
DROP VIEW IF EXISTS document_duplicate_latest_review;
DROP INDEX IF EXISTS idx_document_duplicate_review_pair;
DROP TABLE IF EXISTS document_duplicate_review;
DROP INDEX IF EXISTS idx_document_duplicate_pair_jaccard;
DROP TABLE IF EXISTS document_duplicate_pair;

DELETE FROM task WHERE task_type = 'dupscan';

ALTER TABLE task ALTER COLUMN task_type TYPE TEXT USING task_type::text;

DROP TYPE task_type;

CREATE TYPE task_type AS ENUM (
    'consume', 'enrich', 'thumbnail', 'backup', 'mirror', 'config',
    'tagreconcile', 'thumbbackfill', 'tagmeasure', 'tagidentity', 'tagaudit',
    'tagrejudge', 'migrate-db', 'migrate-storage', 'tagsplitreask'
);

ALTER TABLE task ALTER COLUMN task_type TYPE task_type USING task_type::task_type;
