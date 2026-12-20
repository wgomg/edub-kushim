package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/documents/dupscan"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// Duplicate review actions the API accepts: keeping one side moves the other document into the trash, and
// not_duplicate dismisses the pair.
const (
	DuplicateActionKeepA        = "keep_a"
	DuplicateActionKeepB        = "keep_b"
	DuplicateActionNotDuplicate = "not_duplicate"
)

// Duplicate review outcomes stored on the decision rows: kept_a and kept_b name the kept side (the other
// document moved into the trash), and not_duplicate records the dismissal. They are the vocabulary the
// document_duplicate_review outcome check constraint admits.
const (
	DuplicateOutcomeKeptA        = "kept_a"
	DuplicateOutcomeKeptB        = "kept_b"
	DuplicateOutcomeNotDuplicate = "not_duplicate"
)

// Duplicate scan states reported by ScanStatus: idle when no sweep is live, queued for a pending or
// waiting task and running for a task being processed.
const (
	DuplicateScanStateIdle    = "idle"
	DuplicateScanStateQueued  = "queued"
	DuplicateScanStateRunning = "running"
)

// DuplicateScanStatus is the on-demand sweep status: the state of the latest dupscan task, the batch id
// while one is live, and the completion time of the latest completed sweep, null when none completed yet.
type DuplicateScanStatus struct {
	State           string
	BatchID         string
	LastCompletedAt sql.NullTime
}

// DuplicatePair is one open candidate duplicate pair on the review surface, with the review group it
// belongs to across the whole filtered open queue and both documents' identifying fields. GroupDocs and
// GroupPairs count the group's documents and pairs across every page; GroupID numbers groups by first
// appearance in the exact-Jaccard descending order.
type DuplicatePair struct {
	ID                  int64
	GroupID             int32
	GroupDocs           int32
	GroupPairs          int32
	DocAID              int64
	DocAUUID            string
	DocATitle           string
	DocAOriginalType    string
	DocAFileSize        int64
	DocAPageCount       int32
	DocACreatedAt       sql.NullTime
	DocAHasThumbnail    bool
	DocBID              int64
	DocBUUID            string
	DocBTitle           string
	DocBOriginalType    string
	DocBFileSize        int64
	DocBPageCount       int32
	DocBCreatedAt       sql.NullTime
	DocBHasThumbnail    bool
	Jaccard             float64
	Containment         float64
	TitleJaccard        float64
	AuthorJaccard       sql.NullFloat64
	SameMD5             bool
	SameSHA512          bool
	SameTextHash        bool
	DetectorFingerprint string
	FirstSeenAt         time.Time
	LastSeenAt          time.Time
}

// Duplicates is the duplicate-review service: it lists open candidate pairs grouped into read-time review
// groups, records review decisions — trashing the losing document through the trash service for keep
// actions — reports the sweep status and enqueues on-demand duplicate scans.
type Duplicates struct {
	client   *database.Client
	enqueuer *task.Enqueuer
	trash    *Trash
}

// NewDuplicates wires the review service to the database client (its queries and transaction opener), the
// transactional enqueuer and the trash service that keep decisions use to move the losing document out of
// the live corpus.
func NewDuplicates(client *database.Client, enqueuer *task.Enqueuer, trash *Trash) *Duplicates {
	return &Duplicates{client: client, enqueuer: enqueuer, trash: trash}
}

// List returns one page of open candidate pairs ordered by exact Jaccard descending, each carrying the
// review group it belongs to in the full filtered open queue, plus the total open count under the same
// filters. The title pattern is a LIKE pattern matched against either document's title; minJaccard drops
// pairs below that score; exactOnly keeps pairs whose checksums or extracted text match; a non-positive
// limit returns no pairs but still reports the total.
func (s *Duplicates) List(ctx context.Context, titlePattern string, minJaccard float64, exactOnly bool, limit, offset int32) ([]DuplicatePair, int64, error) {
	total, err := s.client.Queries.CountOpenDocumentDuplicatePairs(ctx, database.CountOpenDocumentDuplicatePairsParams{
		TitlePattern: titlePattern,
		MinJaccard:   minJaccard,
		ExactOnly:    exactOnly,
	})
	if err != nil {
		return nil, 0, errs.FromDB(err, "count open duplicate pairs")
	}
	if limit <= 0 {
		return []DuplicatePair{}, total, nil
	}
	rows, err := s.client.Queries.ListOpenDocumentDuplicatePairs(ctx, database.ListOpenDocumentDuplicatePairsParams{
		TitlePattern: titlePattern,
		MinJaccard:   minJaccard,
		ExactOnly:    exactOnly,
		LimitCount:   limit,
		OffsetCount:  offset,
	})
	if err != nil {
		return nil, 0, errs.FromDB(err, "list open duplicate pairs")
	}
	pairs := make([]DuplicatePair, len(rows))
	for i, row := range rows {
		pairs[i] = DuplicatePair{
			ID:                  row.ID,
			DocAID:              row.DocAID,
			DocAUUID:            row.DocAUuid,
			DocATitle:           row.DocATitle,
			DocAOriginalType:    row.DocAOriginalType,
			DocAFileSize:        row.DocAFileSize,
			DocAPageCount:       row.DocAPageCount,
			DocACreatedAt:       row.DocACreatedAt,
			DocAHasThumbnail:    row.DocAHasThumbnail,
			DocBID:              row.DocBID,
			DocBUUID:            row.DocBUuid,
			DocBTitle:           row.DocBTitle,
			DocBOriginalType:    row.DocBOriginalType,
			DocBFileSize:        row.DocBFileSize,
			DocBPageCount:       row.DocBPageCount,
			DocBCreatedAt:       row.DocBCreatedAt,
			DocBHasThumbnail:    row.DocBHasThumbnail,
			Jaccard:             row.Jaccard,
			Containment:         row.Containment,
			TitleJaccard:        row.TitleJaccard,
			AuthorJaccard:       row.AuthorJaccard,
			SameMD5:             row.SameMd5,
			SameSHA512:          row.SameSha512,
			SameTextHash:        row.SameTextHash,
			DetectorFingerprint: row.DetectorFingerprint,
			FirstSeenAt:         row.FirstSeenAt,
			LastSeenAt:          row.LastSeenAt,
		}
	}
	edges, err := s.client.Queries.ListOpenDocumentDuplicatePairIDs(ctx, database.ListOpenDocumentDuplicatePairIDsParams{
		TitlePattern: titlePattern,
		MinJaccard:   minJaccard,
		ExactOnly:    exactOnly,
	})
	if err != nil {
		return nil, 0, errs.FromDB(err, "list open duplicate pair ids")
	}
	assignDuplicateGroups(pairs, edges)
	return pairs, total, nil
}

// ScanStatus reports the on-demand sweep state from the latest dupscan task: queued for a pending or
// waiting task, running for a processing task, idle otherwise. A live task carries its batch id; the
// completion time of the latest completed sweep is resolved independently, so a queued, running, failed
// or cancelled latest task never blanks out the last successful scan.
func (s *Duplicates) ScanStatus(ctx context.Context) (DuplicateScanStatus, error) {
	status := DuplicateScanStatus{State: DuplicateScanStateIdle}
	lastCompleted, err := s.client.Queries.GetLastCompletedDuplicateScanTask(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DuplicateScanStatus{}, errs.FromDB(err, "load last completed duplicate scan task")
	}
	if err == nil {
		status.LastCompletedAt = lastCompleted
	}
	row, err := s.client.Queries.GetLatestDuplicateScanTask(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return status, nil
	}
	if err != nil {
		return DuplicateScanStatus{}, errs.FromDB(err, "load latest duplicate scan task")
	}
	switch row.Status {
	case types.Task.Status.Pending, types.Task.Status.Waiting:
		status.State = DuplicateScanStateQueued
		status.BatchID = row.BatchID.String
	case types.Task.Status.Processing:
		status.State = DuplicateScanStateRunning
		status.BatchID = row.BatchID.String
	}
	return status, nil
}

// Decide records the operator's outcome for one open candidate pair. keep_a and keep_b refer to the sides
// the caller submitted, whichever order the ids arrive in; not_duplicate dismisses the pair without
// touching either document. The decision is recorded in one transaction that locks the pair row and
// re-checks it open, so concurrent decisions serialize instead of trashing both documents. A keep decision
// then moves the losing document into the trash on the pool after the commit and deletes the just-recorded
// review when the move fails, returning the pair to the queue for a retry. A pair that is not open and
// has no decision holding at the current hashes is not found, and a pair already decided at unchanged
// text is a conflict.
func (s *Duplicates) Decide(ctx context.Context, docAID, docBID int64, action string) error {
	outcome, err := duplicateOutcome(action)
	if err != nil {
		return err
	}
	if docAID == docBID {
		return errs.EInvalid("duplicate decision", fmt.Errorf("document pair needs two distinct documents"))
	}
	if docAID > docBID {
		docAID, docBID = docBID, docAID
		outcome = flipDuplicateOutcome(outcome)
	}
	open, reviewID, err := s.recordDecision(ctx, docAID, docBID, outcome)
	if err != nil {
		return err
	}
	loser := ""
	switch outcome {
	case DuplicateOutcomeKeptA:
		loser = open.DocBUuid
	case DuplicateOutcomeKeptB:
		loser = open.DocAUuid
	default:
		return nil
	}
	if err := s.trash.SoftDelete(ctx, loser); err != nil {
		if derr := s.client.Queries.DeleteDocumentDuplicateReview(ctx, reviewID); derr != nil {
			return fmt.Errorf("soft delete document: %w (removing the recorded duplicate decision also failed: %v)", err, derr)
		}
		return err
	}
	return nil
}

// recordDecision commits the review row for an open pair in a transaction holding the pair row lock, so
// concurrent decisions serialize on the pair and the loser's trash move never runs before the decision
// is durable. A pair that is not open is classified outside the transaction, after the rollback releases
// the connection, so the check never needs a second pool connection while one is held.
func (s *Duplicates) recordDecision(ctx context.Context, docAID, docBID int64, outcome string) (database.GetOpenDocumentDuplicatePairRow, int64, error) {
	var open database.GetOpenDocumentDuplicatePairRow
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return open, 0, fmt.Errorf("begin duplicate decision: %w", err)
	}
	defer tx.Rollback()
	tq := s.client.Queries.WithTx(tx)

	if _, err := tq.LockDocumentDuplicatePair(ctx, database.LockDocumentDuplicatePairParams{
		DocAID: docAID,
		DocBID: docBID,
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return open, 0, s.closedPairError(ctx, docAID, docBID)
		}
		return open, 0, errs.FromDB(err, "lock duplicate pair")
	}
	open, err = tq.GetOpenDocumentDuplicatePair(ctx, database.GetOpenDocumentDuplicatePairParams{
		DocAID: docAID,
		DocBID: docBID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return open, 0, s.closedPairError(ctx, docAID, docBID)
		}
		return open, 0, errs.FromDB(err, "load open duplicate pair")
	}
	reviewID, err := tq.InsertDocumentDuplicateReview(ctx, database.InsertDocumentDuplicateReviewParams{
		DocAID:    docAID,
		DocBID:    docBID,
		Outcome:   outcome,
		TextHashA: open.TextHashA,
		TextHashB: open.TextHashB,
	})
	if err != nil {
		return open, 0, errs.FromDB(err, "record duplicate review")
	}
	if err := tx.Commit(); err != nil {
		return open, 0, fmt.Errorf("commit duplicate decision: %w", err)
	}
	return open, reviewID, nil
}

// closedPairError classifies a decision aimed at a pair that is not open: a pair whose latest decision
// holds at the documents' current text hashes is a conflict, any other pair is not found. The check reads
// the decided_document_duplicate_pair view, so it applies the same rule the open queue uses.
func (s *Duplicates) closedPairError(ctx context.Context, docAID, docBID int64) error {
	_, err := s.client.Queries.GetDecidedDocumentDuplicatePair(ctx, database.GetDecidedDocumentDuplicatePairParams{
		DocAID: docAID,
		DocBID: docBID,
	})
	if err == nil {
		return errs.EConflict("duplicate decision", fmt.Errorf("pair %d-%d is already decided", docAID, docBID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errs.ENotFound("open duplicate pair", err)
	}
	return errs.FromDB(err, "load decided duplicate pair")
}

// EnqueueScan queues one duplicate sweep; a sweep already holding the constant dedup key is a conflict.
func (s *Duplicates) EnqueueScan(ctx context.Context, spec task.BatchSpec) (batchID string, err error) {
	result, err := s.enqueuer.EnqueueTask(ctx, spec, dupscan.SweepSpec())
	if err != nil {
		return "", fmt.Errorf("enqueue duplicate scan: %w", err)
	}
	if result.BatchID == "" {
		return "", errs.EConflict("enqueue duplicate scan", fmt.Errorf("a duplicate scan is already queued"))
	}
	return result.BatchID, nil
}

// duplicateOutcome maps the review action to the stored outcome value; any other action is invalid input.
func duplicateOutcome(action string) (string, error) {
	switch action {
	case DuplicateActionKeepA:
		return DuplicateOutcomeKeptA, nil
	case DuplicateActionKeepB:
		return DuplicateOutcomeKeptB, nil
	case DuplicateActionNotDuplicate:
		return DuplicateOutcomeNotDuplicate, nil
	default:
		return "", errs.EInvalid("duplicate decision", fmt.Errorf("unknown action %q", action))
	}
}

// flipDuplicateOutcome mirrors a kept outcome when the submitted document ids were swapped into the
// canonical order, so keep_a and keep_b keep naming the sides the caller submitted. The dismissal is not
// side-specific and passes through unchanged.
func flipDuplicateOutcome(outcome string) string {
	switch outcome {
	case DuplicateOutcomeKeptA:
		return DuplicateOutcomeKeptB
	case DuplicateOutcomeKeptB:
		return DuplicateOutcomeKeptA
	default:
		return outcome
	}
}

// assignDuplicateGroups labels each returned pair with the connected component of the full filtered open
// queue it belongs to: group ids are numbered by first appearance in the exact-Jaccard descending edge
// order, and the doc and pair counts cover the whole component, so a group that spans pages reports its
// real size on every page. Grouping is derived at read time, never stored. A page pair the edge stream no
// longer carries (the pair set changed between the two reads) keeps the group its documents still belong
// to, or forms its own group when neither document appears in the edges, instead of failing the page.
func assignDuplicateGroups(pairs []DuplicatePair, edges []database.ListOpenDocumentDuplicatePairIDsRow) {
	parent := make(map[int64]int64, len(edges)*2+len(pairs)*2)
	var find func(int64) int64
	find = func(x int64) int64 {
		p, ok := parent[x]
		if !ok {
			parent[x] = x
			return x
		}
		if p != x {
			root := find(p)
			parent[x] = root
			return root
		}
		return x
	}
	union := func(a, b int64) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	for _, edge := range edges {
		union(edge.DocAID, edge.DocBID)
	}
	for i := range pairs {
		union(pairs[i].DocAID, pairs[i].DocBID)
	}

	type groupInfo struct {
		id    int32
		docs  int32
		pairs int32
	}
	groups := make(map[int64]*groupInfo)
	docSets := make(map[int64]map[int64]struct{})
	var next int32
	for _, edge := range edges {
		root := find(edge.DocAID)
		info := groups[root]
		if info == nil {
			next++
			info = &groupInfo{id: next}
			groups[root] = info
		}
		info.pairs++
		set := docSets[root]
		if set == nil {
			set = make(map[int64]struct{})
			docSets[root] = set
		}
		set[edge.DocAID] = struct{}{}
		set[edge.DocBID] = struct{}{}
	}
	for root, info := range groups {
		info.docs = int32(len(docSets[root]))
	}
	for i := range pairs {
		root := find(pairs[i].DocAID)
		info := groups[root]
		if info == nil {
			next++
			info = &groupInfo{id: next, docs: 2, pairs: 1}
			groups[root] = info
		}
		pairs[i].GroupID = info.id
		pairs[i].GroupDocs = info.docs
		pairs[i].GroupPairs = info.pairs
	}
}
