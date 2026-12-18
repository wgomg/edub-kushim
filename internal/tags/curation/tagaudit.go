package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TagAuditDedupKey is the active-dedup key shared by the enqueue path and the task handler so they agree.
const TagAuditDedupKey = "tagaudit"

// TagAudit enqueues completeness audits and serves the coverage review surface: the flagged-document
// card list and the apply, dismiss, and create-value actions.
type TagAudit struct {
	queries  *database.Queries
	enqueuer *task.Enqueuer
}

// NewTagAudit wires the audit enqueue path and the review surface to the queries and the transactional
// enqueuer.
func NewTagAudit(queries *database.Queries, enqueuer *task.Enqueuer) *TagAudit {
	return &TagAudit{queries: queries, enqueuer: enqueuer}
}

// CoverageFlag is one open coverage flag as the review surface shows it: the proposed tag, its coverage
// class and source, and when the audit flagged it.
type CoverageFlag struct {
	ID        int64
	TagName   string
	Class     string
	Source    string
	CreatedAt time.Time
}

// CoverageCard is one flagged document on the coverage review surface: its identity, the newest matching
// flag's time, the tags the document already carries, and its open flags.
type CoverageCard struct {
	DocumentID    int64
	DocumentUUID  string
	DocumentTitle string
	FlaggedAt     time.Time
	CurrentTags   []string
	Flags         []CoverageFlag
}

// CoverageTotals is the count pair behind one coverage list: the flagged documents and their open flags.
type CoverageTotals struct {
	DocumentCount int64
	FlagCount     int64
}

// AuditSpecs returns the task set a completeness audit enqueues: a leading measurement sweep, because the
// audit reads measurement records, the audit pass, and a trailing measurement sweep, because the coverage
// fills attach document tags and arm the measurement's store-changed signal. Both sweeps carry the audit
// family scope, so the batch's leading sweep dedups only other audit sweeps and never suppresses a
// reconcile or maintenance batch.
func AuditSpecs() []task.TaskSpec {
	measureID := uuid.New().String()
	auditID := uuid.New().String()
	measurePayload := json.RawMessage(`{"scope":"` + TagAuditDedupKey + `"}`)
	return []task.TaskSpec{
		{
			Type:    types.Task.Type.TagMeasure,
			TaskID:  measureID,
			Payload: measurePayload,
			Status:  types.Task.Status.Pending,
		},
		{
			Type:         types.Task.Type.TagAudit,
			TaskID:       auditID,
			ParentTaskID: measureID,
			Payload:      json.RawMessage("{}"),
			Status:       types.Task.Status.Waiting,
		},
		{
			Type:         types.Task.Type.TagMeasure,
			ParentTaskID: auditID,
			Payload:      measurePayload,
			Status:       types.Task.Status.Waiting,
		},
	}
}

// Enqueue queues a completeness audit batch and its task through spec, or reports alreadyQueued when one
// is still active.
func (s *TagAudit) Enqueue(ctx context.Context, spec task.BatchSpec) (batchID string, alreadyQueued bool, err error) {
	active, err := s.queries.CountActiveTagAuditBatches(ctx)
	if err != nil {
		return "", false, errs.FromDB(err, "count active tag audit batches")
	}
	if active > 0 {
		return "", true, nil
	}

	result, err := s.enqueuer.EnqueueBatch(ctx, spec, AuditSpecs())
	if err != nil {
		return "", false, errs.FromDB(err, "create tag audit task")
	}
	if result.BatchID == "" {
		return "", true, nil
	}

	return result.BatchID, false, nil
}

// coverageOrderBatch is the number of open flag rows one document-order batch reads; the scan walks the
// open-flag index newest first and stops once the page's documents are collected.
const coverageOrderBatch = int32(500)

// ListCards returns one card per document with open coverage flags, newest matching flag first, together with
// the document and open-flag totals. The filter text narrows cards and flags to tag names that contain it,
// case-insensitively, with LIKE wildcards matched literally; the class and source filters narrow to exact
// values when non-empty.
func (s *TagAudit) ListCards(ctx context.Context, text, class, source string, limit, offset int32) ([]CoverageCard, CoverageTotals, error) {
	pattern := nameFilterPattern(text)
	totals, err := s.queries.CountOpenCoverageTotals(ctx, database.CountOpenCoverageTotalsParams{
		NamePattern:  pattern,
		ClassFilter:  class,
		SourceFilter: source,
	})
	if err != nil {
		return nil, CoverageTotals{}, errs.FromDB(err, "count open coverage flags")
	}
	counts := CoverageTotals{DocumentCount: totals.DocumentCount, FlagCount: totals.FlagCount}
	if limit <= 0 {
		return []CoverageCard{}, counts, nil
	}
	cards := make([]CoverageCard, 0, limit)

	order, err := s.pageDocumentOrder(ctx, pattern, class, source, limit, offset)
	if err != nil {
		return nil, CoverageTotals{}, err
	}
	if len(order) == 0 {
		return cards, counts, nil
	}

	docs, err := s.queries.ListCoverageDocumentsByIDs(ctx, order)
	if err != nil {
		return nil, CoverageTotals{}, errs.FromDB(err, "load coverage documents")
	}
	docByID := make(map[int64]database.ListCoverageDocumentsByIDsRow, len(docs))
	for _, d := range docs {
		docByID[d.DocumentID] = d
	}

	flagRows, err := s.queries.ListOpenTagCoverageFlagsForDocuments(ctx, database.ListOpenTagCoverageFlagsForDocumentsParams{
		DocumentIds:  order,
		NamePattern:  pattern,
		ClassFilter:  class,
		SourceFilter: source,
	})
	if err != nil {
		return nil, CoverageTotals{}, errs.FromDB(err, "list open coverage flags for documents")
	}
	flagIndex := make(map[int64][]CoverageFlag, len(order))
	for _, f := range flagRows {
		flagIndex[f.DocumentID] = append(flagIndex[f.DocumentID], CoverageFlag{
			ID:        f.ID,
			TagName:   f.TagName,
			Class:     f.Class,
			Source:    f.Source,
			CreatedAt: f.CreatedAt,
		})
	}

	tagRows, err := s.queries.ListDocumentTagNamesForDocuments(ctx, order)
	if err != nil {
		return nil, CoverageTotals{}, errs.FromDB(err, "list document tag names")
	}
	tagIndex := make(map[int64][]string, len(order))
	for _, t := range tagRows {
		tagIndex[t.DocumentID] = append(tagIndex[t.DocumentID], t.TagName)
	}

	for _, id := range order {
		doc, ok := docByID[id]
		if !ok {
			continue
		}
		flags := flagIndex[id]
		if len(flags) == 0 {
			continue
		}
		current := tagIndex[id]
		if current == nil {
			current = []string{}
		}
		cards = append(cards, CoverageCard{
			DocumentID:    id,
			DocumentUUID:  doc.DocumentUuid,
			DocumentTitle: doc.DocumentTitle,
			FlaggedAt:     flags[0].CreatedAt,
			CurrentTags:   current,
			Flags:         flags,
		})
	}
	return cards, counts, nil
}

// pageDocumentOrder collects one page of documents in newest-flag order. It walks open flag rows through
// the open-flag index in bounded keyset batches, resuming after the last row each batch returned, and
// stops once the page is full, so the database never re-scans earlier rows or aggregates the whole open
// set to produce one page.
func (s *TagAudit) pageDocumentOrder(ctx context.Context, pattern, class, source string, limit, offset int32) ([]int64, error) {
	order := make([]int64, 0, limit)
	seen := make(map[int64]struct{})
	var skipped int32
	var lastCreatedAt sql.NullTime
	var lastID sql.NullInt64
	for int32(len(order)) < limit {
		rows, err := s.queries.ListOpenCoverageFlagOrder(ctx, database.ListOpenCoverageFlagOrderParams{
			NamePattern:   pattern,
			ClassFilter:   class,
			SourceFilter:  source,
			LastCreatedAt: lastCreatedAt,
			LastID:        lastID,
			RowLimit:      coverageOrderBatch,
		})
		if err != nil {
			return nil, errs.FromDB(err, "scan open coverage flags")
		}
		for _, r := range rows {
			if _, ok := seen[r.DocumentID]; ok {
				continue
			}
			seen[r.DocumentID] = struct{}{}
			if skipped < offset {
				skipped++
				continue
			}
			order = append(order, r.DocumentID)
			if int32(len(order)) == limit {
				break
			}
		}
		if int32(len(order)) == limit || int32(len(rows)) < coverageOrderBatch {
			break
		}
		last := rows[len(rows)-1]
		lastCreatedAt = sql.NullTime{Time: last.CreatedAt, Valid: true}
		lastID = sql.NullInt64{Int64: last.ID, Valid: true}
	}
	return order, nil
}

// ApplyFlag attaches the flagged dimension to the document and records the applied review outcome: the
// operator confirms the gap the audit found.
func (s *TagAudit) ApplyFlag(ctx context.Context, documentID int64, tagName string) error {
	tag, err := s.queries.GetTagByName(ctx, tagName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errs.ENotFound("apply coverage flag", err)
		}
		return errs.FromDB(err, "load flagged tag")
	}
	pair, err := s.queries.LatestTagCoverageEventForPair(ctx, database.LatestTagCoverageEventForPairParams{DocumentID: documentID, TagName: tagName})
	if err != nil {
		return errs.FromDB(err, "load coverage flag")
	}
	if err := s.queries.AddDocumentTag(ctx, database.AddDocumentTagParams{
		DocumentID: documentID,
		TagID:      tag.ID,
		Source:     tags.DocumentTagSourceAudit,
	}); err != nil {
		return errs.FromDB(err, "attach audited tag")
	}
	// the operator action names its producer: a review outcome is never a judged verdict
	return s.queries.InsertTagCoverageAction(ctx, database.InsertTagCoverageActionParams{
		DocumentID:      documentID,
		TagName:         tagName,
		Class:           string(tags.CoverageExplicit),
		Source:          pair.Source,
		Verdict:         json.RawMessage("{}"),
		VerdictModel:    sql.NullString{String: "operator", Valid: true},
		TextHash:        pair.TextHash,
		CriteriaVersion: pair.CriteriaVersion,
		Action:          string(tags.CoverageActionFill),
		ReviewOutcome:   sql.NullString{String: "applied", Valid: true},
		RuleSetVersion:  tags.RuleSetVersion,
	})
}

// DismissFlag records the operator's not-applies outcome: the dismissed pair is authoritative and the next
// audit run does not re-flag it while the document text is unchanged.
func (s *TagAudit) DismissFlag(ctx context.Context, documentID int64, tagName string) error {
	pair, err := s.queries.LatestTagCoverageEventForPair(ctx, database.LatestTagCoverageEventForPairParams{DocumentID: documentID, TagName: tagName})
	if err != nil {
		return errs.FromDB(err, "load coverage flag")
	}
	// the operator action names its producer: a review outcome is never a judged verdict
	return s.queries.InsertTagCoverageAction(ctx, database.InsertTagCoverageActionParams{
		DocumentID:      documentID,
		TagName:         tagName,
		Class:           string(tags.CoverageNotApplies),
		Source:          pair.Source,
		Verdict:         json.RawMessage("{}"),
		VerdictModel:    sql.NullString{String: "operator", Valid: true},
		TextHash:        pair.TextHash,
		CriteriaVersion: pair.CriteriaVersion,
		Action:          string(tags.CoverageActionNone),
		ReviewOutcome:   sql.NullString{String: "not_applies", Valid: true},
		RuleSetVersion:  tags.RuleSetVersion,
	})
}
