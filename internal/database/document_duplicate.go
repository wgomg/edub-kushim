package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// DuplicatePairScore is one scored candidate duplicate pair the scan persists. AuthorJaccard is null
// when either document carries no author data, so the stored column stays NULL instead of reading as
// zero similarity.
type DuplicatePairScore struct {
	DocAID              int64
	DocBID              int64
	Jaccard             float64
	Containment         float64
	TitleJaccard        float64
	AuthorJaccard       sql.NullFloat64
	SameMD5             bool
	SameSHA512          bool
	SameTextHash        bool
	DetectorFingerprint string
}

// UpsertDocumentDuplicatePairs stores scored candidate duplicate pairs in chunks of 500, refreshing the
// signals, the exact-identity flags, the detector fingerprint and last_seen_at while first_seen_at keeps
// the first observation. Existing rows are matched on the canonical (doc_a_id, doc_b_id) pair.
func UpsertDocumentDuplicatePairs(ctx context.Context, db *sql.DB, pairs []DuplicatePairScore) error {
	const batchSize = 500
	for start := 0; start < len(pairs); start += batchSize {
		end := min(start+batchSize, len(pairs))
		chunk := pairs[start:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO document_duplicate_pair (
    doc_a_id, doc_b_id, jaccard, containment, title_jaccard, author_jaccard,
    same_md5, same_sha512, same_text_hash, detector_fingerprint, first_seen_at, last_seen_at
) VALUES `)
		args := make([]any, 0, len(chunk)*10)
		for i, pair := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			base := i * 10
			sb.WriteString(fmt.Sprintf("($%d::bigint, $%d::bigint, $%d::double precision, $%d::double precision, $%d::double precision, $%d::double precision, $%d::boolean, $%d::boolean, $%d::boolean, $%d::text, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9, base+10))
			args = append(args,
				pair.DocAID, pair.DocBID, pair.Jaccard, pair.Containment, pair.TitleJaccard,
				pair.AuthorJaccard, pair.SameMD5, pair.SameSHA512, pair.SameTextHash,
				pair.DetectorFingerprint,
			)
		}
		sb.WriteString(`
ON CONFLICT (doc_a_id, doc_b_id) DO UPDATE SET
    jaccard = EXCLUDED.jaccard,
    containment = EXCLUDED.containment,
    title_jaccard = EXCLUDED.title_jaccard,
    author_jaccard = EXCLUDED.author_jaccard,
    same_md5 = EXCLUDED.same_md5,
    same_sha512 = EXCLUDED.same_sha512,
    same_text_hash = EXCLUDED.same_text_hash,
    detector_fingerprint = EXCLUDED.detector_fingerprint,
    last_seen_at = CURRENT_TIMESTAMP`)

		if _, err := db.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("upsert duplicate pairs batch: %w", err)
		}
	}
	return nil
}
