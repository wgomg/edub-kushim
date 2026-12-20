package dupscan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/task"
)

// scanPageSize is the keyset page on live documents the sweep streams and the chunk size for candidate
// text and author lookups.
const scanPageSize = 500

// maxEnumeratedGroupPairs bounds the complete pair set a single candidate posting or tier-0 group may
// contribute. Larger groups expand as a star from their first document plus a chain between group neighbours
// instead: the bounded edge set keeps every member connected in one read-time cluster without materializing
// the group's quadratic pair set.
const maxEnumeratedGroupPairs = 4096

// TaskHandler runs one full-corpus duplicate sweep as a dupscan task.
type TaskHandler struct {
	getConfig func() *config.Config
	logger    *log.Logger
	client    *database.Client
}

// NewTaskHandler wires the sweep to the live configuration (its threshold), the logger and the database
// client.
func NewTaskHandler(getConfig func() *config.Config, logger *log.Logger, client *database.Client) *TaskHandler {
	return &TaskHandler{getConfig: getConfig, logger: logger, client: client}
}

// Handle runs one duplicate sweep over the live documents at the configured reporting threshold. It
// reports progress on the task row and returns the sweep report as the task result; failures are database
// reads or writes during the scan, or marshalling the report afterwards.
func (h *TaskHandler) Handle(ctx context.Context, t task.Task) (json.RawMessage, error) {
	tracker := task.NewProgressTracker(h.client.Queries, t.TaskID)
	report, err := h.sweep(ctx, tracker.Set, h.getConfig().Duplicates.Threshold)
	if err != nil {
		return nil, fmt.Errorf("duplicate scan: %w", err)
	}
	h.logger.Info("", "duplicate scan: documents=%d candidates=%d decided=%d reported=%d threshold=%.2f",
		report.Documents, report.CandidatePairs, report.SkippedDecided, report.ReportedPairs, report.Threshold)
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("marshal duplicate scan report: %w", err)
	}
	return raw, nil
}

// SweepReport is the result a dupscan task records: the live documents streamed, the candidate pairs
// the signature banding and exact-identity grouping proposed, how many were skipped as already decided,
// how many reached exact verification (including pairs below the threshold), how many scored pairs were
// persisted, and how many of those carry an exact-identity flag.
type SweepReport struct {
	Documents           int     `json:"documents"`
	CandidatePairs      int     `json:"candidate_pairs"`
	SkippedDecided      int     `json:"skipped_decided"`
	VerifiedPairs       int     `json:"verified_pairs"`
	ReportedPairs       int     `json:"reported_pairs"`
	Tier0Pairs          int     `json:"tier0_pairs"`
	Threshold           float64 `json:"threshold"`
	DetectorFingerprint string  `json:"detector_fingerprint"`
}

// docMeta is one live document as the sweep keeps it in memory: its metadata, title tokens, author names
// and LSH band keys, never its extracted text.
type docMeta struct {
	id       int64
	md5      string
	sha512   string
	textHash string
	titleSet []uint64
	authors  []string
	bands    [lshBands]uint64
}

// bandKey identifies one LSH band posting list: the candidates are the pairs of documents sharing a key.
type bandKey struct {
	band int
	hash uint64
}

// bandPosting is one document's membership in an LSH band. The sweep keeps postings in a flat slice and
// sorts it before candidate generation, so the band index costs no map entry or slice allocation per
// document-band.
type bandPosting struct {
	key bandKey
	idx int32
}

// pairIdx is one candidate pair of document indexes into the streamed slice; a is always below b.
type pairIdx struct {
	a, b int
}

// reviewPairKey identifies one canonical document pair in the decided-pair index.
type reviewPairKey struct {
	docA, docB int64
}

// sweep streams the live corpus into in-memory signatures, proposes candidate pairs through the LSH
// band index and the tier-0 exact groups, drops pairs the decided_document_duplicate_pair view already
// holds at both documents' current text hashes, verifies the rest against exact shingle sets, and persists
// every pair that is exact-identical or reaches the threshold.
func (h *TaskHandler) sweep(ctx context.Context, progress task.ProgressFunc, threshold float64) (SweepReport, error) {
	report := SweepReport{Threshold: threshold, DetectorFingerprint: DetectorFingerprint}
	emptyTextHash := sha256Hex("")

	postings := make([]bandPosting, 0, scanPageSize*lshBands)
	md5Groups := make(map[string][]int)
	shaGroups := make(map[string][]int)
	textHashGroups := make(map[string][]int)
	var docs []docMeta
	var afterID int64
	for {
		page, err := h.client.Queries.ListLiveDocumentsForDuplicateScan(ctx, database.ListLiveDocumentsForDuplicateScanParams{
			AfterID:  afterID,
			RowLimit: scanPageSize,
		})
		if err != nil {
			return SweepReport{}, fmt.Errorf("stream live documents: %w", err)
		}
		if len(page) == 0 {
			break
		}
		ids := make([]int64, len(page))
		for i, row := range page {
			ids[i] = row.ID
		}
		authors, err := h.authorSets(ctx, ids)
		if err != nil {
			return SweepReport{}, err
		}
		postings = slices.Grow(postings, len(page)*lshBands)
		for _, row := range page {
			idx := len(docs)
			meta := docMeta{
				id:       row.ID,
				md5:      row.Md5Checksum,
				sha512:   row.Sha512Checksum,
				textHash: row.TextHash,
				titleSet: titleTokenSet(row.Title),
				authors:  authors[row.ID],
				bands:    bandKeys(row.TextContent, stringHash64(row.DocumentID)),
			}
			docs = append(docs, meta)
			if meta.md5 != "" {
				md5Groups[meta.md5] = append(md5Groups[meta.md5], idx)
			}
			if meta.sha512 != "" {
				shaGroups[meta.sha512] = append(shaGroups[meta.sha512], idx)
			}
			if meta.textHash != "" && !(row.TextContent == "" && meta.textHash == emptyTextHash) {
				textHashGroups[meta.textHash] = append(textHashGroups[meta.textHash], idx)
			}
			for b := range lshBands {
				postings = append(postings, bandPosting{
					key: bandKey{band: b, hash: meta.bands[b]},
					idx: int32(idx),
				})
			}
		}
		afterID = page[len(page)-1].ID
		if len(page) < scanPageSize {
			break
		}
		progress("stream", fmt.Sprintf("%d documents scanned", len(docs)), 0)
	}
	report.Documents = len(docs)
	if len(docs) == 0 {
		return report, nil
	}

	candidates := candidatePairs(postings, md5Groups, shaGroups, textHashGroups)
	report.CandidatePairs = len(candidates)

	candidateDocs := make(map[int64]struct{}, len(candidates)*2)
	var candidateDocIDs []int64
	for _, pr := range candidates {
		for _, di := range [2]int{pr.a, pr.b} {
			id := docs[di].id
			if _, ok := candidateDocs[id]; ok {
				continue
			}
			candidateDocs[id] = struct{}{}
			candidateDocIDs = append(candidateDocIDs, id)
		}
	}
	slices.Sort(candidateDocIDs)
	decided, err := h.decidedPairs(ctx, candidateDocIDs)
	if err != nil {
		return SweepReport{}, err
	}
	open := make([]pairIdx, 0, len(candidates))
	for _, pr := range candidates {
		a, b := docs[pr.a], docs[pr.b]
		if _, ok := decided[reviewPairKey{docA: a.id, docB: b.id}]; ok {
			report.SkippedDecided++
			continue
		}
		open = append(open, pr)
	}

	needed := make(map[int64]struct{}, len(open)*2)
	var ids []int64
	for _, pr := range open {
		for _, di := range [2]int{pr.a, pr.b} {
			id := docs[di].id
			if _, ok := needed[id]; ok {
				continue
			}
			needed[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	texts := make(map[int64]string, len(ids))
	for start := 0; start < len(ids); start += scanPageSize {
		end := min(start+scanPageSize, len(ids))
		rows, err := h.client.Queries.GetDocumentTextsForDuplicateScan(ctx, ids[start:end])
		if err != nil {
			return SweepReport{}, fmt.Errorf("load candidate texts: %w", err)
		}
		for _, row := range rows {
			texts[row.ID] = row.TextContent
		}
	}
	progress("verify", fmt.Sprintf("%d candidate pairs to verify", len(open)), 50)

	shingleSets := make(map[int][]uint64, len(ids))
	shinglesFor := func(di int) ([]uint64, bool) {
		if set, ok := shingleSets[di]; ok {
			return set, true
		}
		text, ok := texts[docs[di].id]
		if !ok {
			return nil, false
		}
		delete(texts, docs[di].id)
		set := exactShingleSet(text)
		shingleSets[di] = set
		return set, true
	}

	pending := make([]database.DuplicatePairScore, 0)
	for _, pr := range open {
		a, b := docs[pr.a], docs[pr.b]
		sa, okA := shinglesFor(pr.a)
		sb, okB := shinglesFor(pr.b)
		if !okA || !okB {
			continue
		}
		report.VerifiedPairs++
		jaccard, containment := jaccardSorted(sa, sb)
		sameMD5 := a.md5 != "" && a.md5 == b.md5
		sameSHA512 := a.sha512 != "" && a.sha512 == b.sha512
		sameTextHash := a.textHash != "" && a.textHash == b.textHash
		tier0 := sameMD5 || sameSHA512 || sameTextHash
		if !tier0 && jaccard < threshold {
			continue
		}
		author := sql.NullFloat64{}
		if score, ok := authorJaccard(a.authors, b.authors); ok {
			author = sql.NullFloat64{Float64: score, Valid: true}
		}
		pending = append(pending, database.DuplicatePairScore{
			DocAID:              a.id,
			DocBID:              b.id,
			Jaccard:             jaccard,
			Containment:         containment,
			TitleJaccard:        setJaccard(a.titleSet, b.titleSet),
			AuthorJaccard:       author,
			SameMD5:             sameMD5,
			SameSHA512:          sameSHA512,
			SameTextHash:        sameTextHash,
			DetectorFingerprint: DetectorFingerprint,
		})
		report.ReportedPairs++
		if tier0 {
			report.Tier0Pairs++
		}
	}
	if err := database.UpsertDocumentDuplicatePairs(ctx, h.client.DB(), pending); err != nil {
		return SweepReport{}, err
	}
	progress("report", fmt.Sprintf("%d pairs reported", report.ReportedPairs), 100)
	return report, nil
}

// decidedPairs returns the candidate pairs whose latest review decision already holds at both documents'
// current text hashes, read from the decided_document_duplicate_pair view so the sweep applies the same
// rule the open queue uses.
func (h *TaskHandler) decidedPairs(ctx context.Context, documentIDs []int64) (map[reviewPairKey]struct{}, error) {
	decided := make(map[reviewPairKey]struct{})
	if len(documentIDs) == 0 {
		return decided, nil
	}
	rows, err := h.client.Queries.ListDecidedDocumentDuplicatePairs(ctx, database.ListDecidedDocumentDuplicatePairsParams{
		DocAIds: documentIDs,
		DocBIds: documentIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("load decided duplicate pairs: %w", err)
	}
	for _, row := range rows {
		decided[reviewPairKey{docA: row.DocAID, docB: row.DocBID}] = struct{}{}
	}
	return decided, nil
}

// candidatePairs collects the unordered document pairs proposed by the LSH band postings and by the
// tier-0 exact groups (identical MD5, SHA-512 or text hash), each pair with its lower index first and the
// result sorted by index pair so one sweep always visits pairs in the same order. The postings slice is
// sorted in place; equal keys are ordered by document index, so oversized groups expand deterministically.
func candidatePairs(postings []bandPosting, groups ...map[string][]int) []pairIdx {
	sort.Slice(postings, func(i, j int) bool {
		if postings[i].key.band != postings[j].key.band {
			return postings[i].key.band < postings[j].key.band
		}
		if postings[i].key.hash != postings[j].key.hash {
			return postings[i].key.hash < postings[j].key.hash
		}
		return postings[i].idx < postings[j].idx
	})
	set := make(map[pairIdx]struct{})
	for start := 0; start < len(postings); {
		end := start + 1
		for end < len(postings) && postings[end].key == postings[start].key {
			end++
		}
		if end-start > 1 {
			group := make([]int, end-start)
			for i := start; i < end; i++ {
				group[i-start] = int(postings[i].idx)
			}
			addCandidateGroup(set, group)
		}
		start = end
	}
	for _, groupSet := range groups {
		for _, group := range groupSet {
			addCandidateGroup(set, group)
		}
	}
	out := make([]pairIdx, 0, len(set))
	for pr := range set {
		out = append(out, pr)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].a != out[j].a {
			return out[i].a < out[j].a
		}
		return out[i].b < out[j].b
	})
	return out
}

// addCandidateGroup proposes the pairs of one posting list or tier-0 group. A group up to the complete
// enumeration bound contributes every unordered pair; an oversized group contributes a star from its
// first document plus a chain between neighbours, which keeps the group connected in one cluster while
// bounding the proposed pairs linearly.
func addCandidateGroup(set map[pairIdx]struct{}, group []int) {
	if len(group) < 2 {
		return
	}
	if len(group)*(len(group)-1)/2 <= maxEnumeratedGroupPairs {
		for i := range group {
			for j := i + 1; j < len(group); j++ {
				addCandidatePair(set, group[i], group[j])
			}
		}
		return
	}
	first := group[0]
	for i := 1; i < len(group); i++ {
		addCandidatePair(set, first, group[i])
		if i+1 < len(group) {
			addCandidatePair(set, group[i], group[i+1])
		}
	}
}

// addCandidatePair records one unordered pair with the lower document index first, ignoring self pairs.
func addCandidatePair(set map[pairIdx]struct{}, i, j int) {
	if i > j {
		i, j = j, i
	}
	if i != j {
		set[pairIdx{a: i, b: j}] = struct{}{}
	}
}

// authorSets returns each document's sorted unique author names from the document_people rows whose
// people type is author; a document without author rows is absent from the map.
func (h *TaskHandler) authorSets(ctx context.Context, documentIDs []int64) (map[int64][]string, error) {
	rows, err := h.client.Queries.ListAuthorNamesForDocuments(ctx, documentIDs)
	if err != nil {
		return nil, fmt.Errorf("load author names: %w", err)
	}
	sets := make(map[int64]map[string]struct{}, len(documentIDs))
	for _, row := range rows {
		name := strings.TrimSpace(row.NormalizedName)
		if name == "" {
			continue
		}
		set := sets[row.DocumentID]
		if set == nil {
			set = make(map[string]struct{})
			sets[row.DocumentID] = set
		}
		set[name] = struct{}{}
	}
	out := make(map[int64][]string, len(sets))
	for id, set := range sets {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		out[id] = names
	}
	return out, nil
}

// sha256Hex returns the hex SHA-256 a text's text_hash column holds; the empty-text digest identifies
// documents whose extracted text is empty so they never join an exact-text group.
func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
