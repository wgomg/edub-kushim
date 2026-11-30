// Package curation is the tag store's human-facing operations: reading and searching the vocabulary,
// creating tags through the deterministic identity plan, renaming, deleting with blocklist bookkeeping,
// promoting provisional tags, managing deleted-tag records, and keeping the matcher's embedding store
// in sync with the tags table. It is the single owner of the tag-store invariants; the pipeline side
// applies its writes through this package; consolidation flows are documented in
// docs/developer-guide/consolidation.md.
package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TagUpdatePair is one rename request: the tag's id and its new name.
type TagUpdatePair struct {
	ID   int64
	Name string
}

// DeletedTagKindBlocked records an operator deletion in the deleted_tag blocklist.
const DeletedTagKindBlocked = "blocked"

// DocumentTagSourceEnrich marks document tag rows created by the enrichment pipeline.
const DocumentTagSourceEnrich = "enrich"

// DocumentTagSourceAudit marks document tag rows attached by the completeness audit's fills: an
// evidence-recorded, reversible attachment that a re-enrichment does not clear.
const DocumentTagSourceAudit = "audit"

// Tag is the tag store's read, write and administration surface: CRUD,
// planned registrations, aliases, deleted tags, promotion, and the sync
// that keeps the matcher's embedding store aligned with the tags table.
type Tag struct {
	client   *database.Client
	embedder matcher.Embedder
	logger   *log.Logger
}

// NewTag wires the store; embedder is the matcher-side vocabulary the
// tag mutations keep in sync.
func NewTag(client *database.Client, logger *log.Logger, embedder matcher.Embedder) *Tag {
	return &Tag{
		client:   client,
		embedder: embedder,
		logger:   logger,
	}
}

// Close releases the embedder.
func (s *Tag) Close() error {
	s.embedder.Close()
	return nil
}

// Get returns one tag by id, errs.KindNotFound when absent.
func (s *Tag) Get(ctx context.Context, id int64) (database.Tag, error) {
	tag, err := s.client.Queries.GetTag(ctx, id)
	if err != nil {
		return database.Tag{}, errs.FromDB(err, "get tag")
	}
	return tag, nil
}

// GetByName returns one tag by its exact name.
func (s *Tag) GetByName(ctx context.Context, name string) (database.Tag, error) {
	tag, err := s.client.Queries.GetTagByName(ctx, name)
	if err != nil {
		return database.Tag{}, errs.FromDB(err, "get tag by name")
	}
	return tag, nil
}

// Count returns how many tags exist.
func (s *Tag) Count(ctx context.Context) (int64, error) {
	count, err := s.client.Queries.CountTags(ctx)
	if err != nil {
		return 0, errs.FromDB(err, "count tags")
	}
	return count, nil
}

// CountByName counts the tags whose name or recorded alias contains the text; LIKE wildcards in the
// text are matched literally.
func (s *Tag) CountByName(ctx context.Context, text string) (int64, error) {
	count, err := s.client.Queries.CountTagsByName(ctx, database.LikeContains(text))
	if err != nil {
		return 0, errs.FromDB(err, "count tags by name")
	}
	return count, nil
}

// ListAll returns every tag, promoted and provisional.
func (s *Tag) ListAll(ctx context.Context) ([]database.Tag, error) {
	tags, err := s.client.Queries.ListAllTags(ctx)
	if err != nil {
		return nil, errs.FromDB(err, "list all tags")
	}
	return tags, nil
}

// ListWithDocumentCount pages all tags with their live document counts.
func (s *Tag) ListWithDocumentCount(ctx context.Context, limit, offset int32) ([]database.ListTagsWithDocumentCountRow, error) {
	tags, err := s.client.Queries.ListTagsWithDocumentCount(ctx, database.ListTagsWithDocumentCountParams{
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, errs.FromDB(err, "list tags with document count")
	}
	return tags, nil
}

// SearchByNameWithDocumentCount pages the tags whose name or recorded alias contains the text, with
// their live document counts; LIKE wildcards in the text are matched literally.
func (s *Tag) SearchByNameWithDocumentCount(ctx context.Context, text string, limit, offset int32) ([]database.SearchTagsByNameWithDocumentCountRow, error) {
	tags, err := s.client.Queries.SearchTagsByNameWithDocumentCount(ctx, database.SearchTagsByNameWithDocumentCountParams{
		Name:   database.LikeContains(text),
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, errs.FromDB(err, "search tags with document count")
	}
	return tags, nil
}

// ProvisionalFilter narrows the provisional queue by name substring, rubric criterion state, verdict
// class and review state; an empty field leaves that dimension unfiltered. The boolean criterion fields
// carry 'true', 'false' or 'absent', PersonClass carries one of the rubric's five class values or 'absent',
// the Verdict carries 'none', 'admit', 'defer' or 'reject', and the States field holds the values from
// ProvisionalStateValues list whose multiple entries combine as alternatives, with the legacy Verdict
// dimension staying independent of States. OldestFirst reverses the default newest-first page order.
type ProvisionalFilter struct {
	NameContains  string
	SubjectMatter string
	Dimension     string
	PersonClass   string
	Atomic        string
	NotFormGenre  string
	Defer         string
	Verdict       string
	States        []string
	OldestFirst   bool
}

// provisionalStates is the canonical state vocabulary the queue's state filter accepts, in the order
// the review menu offers it: the verdict classes first, then the journal-backed blockers, and then the
// derived worklist classes; each entry pairs a value with the count column reporting it, so the set
// of accepted values and the facet map cannot drift apart.
type provisionalState struct {
	value string
	count func(database.CountProvisionalTagsRow) int64
}

var provisionalStates = []provisionalState{
	{"no_verdict", func(row database.CountProvisionalTagsRow) int64 { return row.NoVerdict }},
	{"admitted", func(row database.CountProvisionalTagsRow) int64 { return row.Admitted }},
	{"deferred", func(row database.CountProvisionalTagsRow) int64 { return row.Deferred }},
	{"rejected", func(row database.CountProvisionalTagsRow) int64 { return row.Rejected }},
	{"accepted", func(row database.CountProvisionalTagsRow) int64 { return row.Accepted }},
	{"identity_pending", func(row database.CountProvisionalTagsRow) int64 { return row.IdentityPending }},
	{"identity_hold", func(row database.CountProvisionalTagsRow) int64 { return row.IdentityHold }},
	{"split_hold", func(row database.CountProvisionalTagsRow) int64 { return row.SplitHold }},
	{"degraded", func(row database.CountProvisionalTagsRow) int64 { return row.Degraded }},
	{"demoted", func(row database.CountProvisionalTagsRow) int64 { return row.Demoted }},
	{"needs_decision", func(row database.CountProvisionalTagsRow) int64 { return row.NeedsDecision }},
	{"unblocked", func(row database.CountProvisionalTagsRow) int64 { return row.Unblocked }},
}

// ProvisionalStateValues returns every value that the provisional queue's state filter accepts, in the
// order the review menu offers it.
func ProvisionalStateValues() []string {
	values := make([]string, 0, len(provisionalStates))
	for _, state := range provisionalStates {
		values = append(values, state.value)
	}
	return values
}

// ListProvisional pages the not-yet-promoted tags with their live document counts, keeping only the
// rows matching the filter.
func (s *Tag) ListProvisional(ctx context.Context, filter ProvisionalFilter, limit, offset int32) ([]database.ListProvisionalTagsWithDocumentCountRow, error) {
	tags, err := s.client.Queries.ListProvisionalTagsWithDocumentCount(ctx, database.ListProvisionalTagsWithDocumentCountParams{
		PolicyVersion:          analyzer.TagQualityVersion,
		States:                 filter.States,
		JournalFlags:           needsJournalFlags(filter.States),
		IdentityHoldKinds:      tags.IdentityHoldKinds(),
		SplitCriteriaVersion:   analyzer.TagSplitVersion,
		CompositionHoldReasons: tags.CompositionHoldReasons(),
		NamePattern:            nameFilterPattern(filter.NameContains),
		SubjectMatterState:     filter.SubjectMatter,
		DimensionState:         filter.Dimension,
		PersonClass:            filter.PersonClass,
		AtomicState:            filter.Atomic,
		NotFormGenreState:      filter.NotFormGenre,
		DeferState:             filter.Defer,
		VerdictState:           filter.Verdict,
		OldestFirst:            filter.OldestFirst,
		PageOffset:             offset,
		PageLimit:              limit,
	})
	if err != nil {
		return nil, errs.FromDB(err, "list provisional tags")
	}
	return tags, nil
}

// CountProvisional counts the not-yet-promoted tags matching the filter and, when facet counts are being
// requested, it also counts them for every review state under the same name and rubric constraints.
// The filter's States are ignored for the facet counts so the review menu can show how many entries
// each unselected value would add; facets are nil when not requested.
func (s *Tag) CountProvisional(ctx context.Context, filter ProvisionalFilter, facets bool) (int64, map[string]int64, error) {
	row, err := s.client.Queries.CountProvisionalTags(ctx, database.CountProvisionalTagsParams{
		PolicyVersion:          analyzer.TagQualityVersion,
		States:                 filter.States,
		JournalFlags:           facets || needsJournalFlags(filter.States),
		IdentityHoldKinds:      tags.IdentityHoldKinds(),
		SplitCriteriaVersion:   analyzer.TagSplitVersion,
		CompositionHoldReasons: tags.CompositionHoldReasons(),
		NamePattern:            nameFilterPattern(filter.NameContains),
		SubjectMatterState:     filter.SubjectMatter,
		DimensionState:         filter.Dimension,
		PersonClass:            filter.PersonClass,
		AtomicState:            filter.Atomic,
		NotFormGenreState:      filter.NotFormGenre,
		DeferState:             filter.Defer,
		VerdictState:           filter.Verdict,
	})
	if err != nil {
		return 0, nil, errs.FromDB(err, "count provisional tags")
	}
	if !facets {
		return row.Total, nil, nil
	}
	return row.Total, stateFacetCounts(row), nil
}

// stateFacetCounts reports the per-state counts from one count row, keyed by the canonical state value
// list so a caller can never enumerate a value the filter rejects.
func stateFacetCounts(row database.CountProvisionalTagsRow) map[string]int64 {
	counts := make(map[string]int64, len(provisionalStates))
	for _, state := range provisionalStates {
		counts[state.value] = state.count(row)
	}
	return counts
}

// needsJournalFlags reports whether any selected review state is derived from the identity or composition
// journals, so the list and count queries can skip those journal EXISTS reads for the verdict-only and
// demoted state filters.
func needsJournalFlags(states []string) bool {
	for _, state := range states {
		switch state {
		case "identity_pending", "identity_hold", "split_hold", "degraded",
			"needs_decision", "unblocked":
			return true
		}
	}
	return false
}

// LatestQualityEventsForNames returns the most recent quality verdict per
// tag name under the current quality rule version.
func (s *Tag) LatestQualityEventsForNames(ctx context.Context, names []string) ([]database.LatestTagQualityEventsForNamesRow, error) {
	rows, err := s.client.Queries.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: analyzer.TagQualityVersion,
		TagNames:      names,
	})
	if err != nil {
		return nil, errs.FromDB(err, "latest tag quality events")
	}
	return rows, nil
}

// PendingIdentityCounts returns, per name, how many identity events are
// still pending judgement.
func (s *Tag) PendingIdentityCounts(ctx context.Context, names []string) (map[string]int64, error) {
	rows, err := s.client.Queries.PendingTagIdentityCountsByNames(ctx, names)
	if err != nil {
		return nil, errs.FromDB(err, "pending tag identity counts")
	}
	counts := make(map[string]int64, len(rows))
	for _, row := range rows {
		counts[row.Name] = row.PendingCount
	}
	return counts, nil
}

// CountPendingIdentity counts the identity events still awaiting a
// verdict across the whole store.
func (s *Tag) CountPendingIdentity(ctx context.Context) (int64, error) {
	count, err := s.client.Queries.CountPendingTagIdentityEvents(ctx)
	if err != nil {
		return 0, errs.FromDB(err, "count pending identity events")
	}
	return count, nil
}

// IdentityHeldNamesAnyVersion returns, per name, the hold detail its refused fold produced — the live store
// anchor and the judged fold-relation class beside it. It reads holds stamp-agnostically, matching the
// guards and the review badge, so a hold minted under an older rule-set version stays visible and
// clearable; names without a hold are absent from the result.
func (s *Tag) IdentityHeldNamesAnyVersion(ctx context.Context, names []string) (map[string]tags.IdentityHold, error) {
	held, err := tags.IdentityHeldNamesAnyVersion(ctx, s.client.Queries, names)
	if err != nil {
		return nil, errs.FromDB(err, "identity held names")
	}
	return held, nil
}

// CompositionHeldNames returns, per name, the reason its latest composition verdict under the current
// split criteria version withholds promotion; names without a hold are absent from the result.
func (s *Tag) CompositionHeldNames(ctx context.Context, names []string) (map[string]string, error) {
	held, err := tags.CompositionHeldNames(ctx, s.client.Queries, names, analyzer.TagSplitVersion)
	if err != nil {
		return nil, errs.FromDB(err, "composition held names")
	}
	return held, nil
}

// LatestCompositionEventsForNames returns the most recent decomposition event per candidate name, whatever
// its criteria version — the review surface reads it, not the hold.
func (s *Tag) LatestCompositionEventsForNames(ctx context.Context, names []string) ([]database.LatestCompositionEventsForNamesRow, error) {
	rows, err := s.client.Queries.LatestCompositionEventsForNames(ctx, names)
	if err != nil {
		return nil, errs.FromDB(err, "latest composition events")
	}
	return rows, nil
}

// AddToStore embeds the names into the matcher store, best-effort.
func (s *Tag) AddToStore(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	s.encodeAndAddBatch(ctx, names)
}

// Update renames tags in bulk, returning one result per pair (invalid,
// not found, no-op, conflict, or updated). Renamed promoted tags are
// re-embedded and their old names leave the matcher store.
func (s *Tag) Update(ctx context.Context, pairs []TagUpdatePair) ([]types.UpdateResult[database.Tag], error) {
	results := make([]types.UpdateResult[database.Tag], len(pairs))
	var newNames []string
	type rename struct {
		idx     int
		oldName string
		name    string
	}
	var renames []rename

	allTags, err := s.client.Queries.ListAllTags(ctx)
	if err != nil {
		return nil, errs.FromDB(err, "load all tags")
	}
	tagMap := make(map[int64]database.Tag, len(allTags))
	nameMap := make(map[string]database.Tag, len(allTags))
	for _, t := range allTags {
		tagMap[t.ID] = t
		nameMap[t.Name] = t
	}

	for i, p := range pairs {
		name := textnorm.NormalizeTag(p.Name)
		if name == "" {
			results[i] = types.UpdateResult[database.Tag]{Status: types.UpdateInvalid}
			continue
		}

		old, ok := tagMap[p.ID]
		if !ok {
			results[i] = types.UpdateResult[database.Tag]{Status: types.UpdateNotFound}
			continue
		}

		if name == old.Name {
			results[i] = types.UpdateResult[database.Tag]{Entity: old, Status: types.Noop}
			continue
		}

		if existing, ok := nameMap[name]; ok && existing.ID != p.ID {
			results[i] = types.UpdateResult[database.Tag]{Entity: existing, Status: types.UpdateConflict}
			continue
		}

		if err := s.client.Queries.UpdateTag(ctx, database.UpdateTagParams{
			Name: textnorm.NormalizeTag(name),
			ID:   p.ID,
		}); err != nil {
			if errs.IsConstraint(err) {
				var existing database.Tag
				if e, ok := nameMap[name]; ok {
					existing = e
				}
				results[i] = types.UpdateResult[database.Tag]{Entity: existing, Status: types.UpdateConflict}
				continue
			}
			return nil, errs.FromDB(err, "update tag")
		}

		if old.PromotedAt.Valid {
			newNames = append(newNames, name)
		}
		renames = append(renames, rename{idx: i, oldName: old.Name, name: name})
	}

	for _, r := range renames {
		if err := s.embedder.RemoveFromStore(ctx, []string{r.oldName}); err != nil {
			s.logger.Error("", "tag service: remove from store: %v", err)
		}
	}

	if len(newNames) > 0 {
		s.encodeAndAddBatch(ctx, newNames)
	}

	for _, r := range renames {
		updatedTag := database.Tag{
			ID:   pairs[r.idx].ID,
			Name: r.name,
		}
		results[r.idx] = types.UpdateResult[database.Tag]{Entity: updatedTag, Status: types.Updated}
	}

	return results, nil
}

// Delete removes tags and records each name in the deleted-tag blocklist
// (kind blocked) so the same vocabulary is not recreated silently; their
// names leave the matcher store.
func (s *Tag) Delete(ctx context.Context, ids []int64) ([]types.DeleteResult, error) {
	results := make([]types.DeleteResult, len(ids))

	allTags, err := s.client.Queries.ListAllTags(ctx)
	if err != nil {
		return nil, errs.FromDB(err, "load all tags")
	}
	tagMap := make(map[int64]database.Tag, len(allTags))
	for _, t := range allTags {
		tagMap[t.ID] = t
	}

	for i, id := range ids {
		tag, ok := tagMap[id]
		if !ok {
			results[i] = types.DeleteResult{ID: id, Status: types.DeleteNotFound}
			continue
		}

		if err := s.client.Queries.DeleteTag(ctx, id); err != nil {
			return nil, errs.FromDB(err, "delete tag")
		}

		if err := s.client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
			Name: textnorm.NormalizeTag(tag.Name),
			Kind: DeletedTagKindBlocked,
		}); err != nil {
			s.logger.Error("", "tag service: record deleted tag %q: %v", tag.Name, err)
		}

		if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
			s.logger.Error("", "tag service: remove from store: %v", err)
		}
		results[i] = types.DeleteResult{ID: id, Status: types.Deleted}
	}

	return results, nil
}

// Retire removes one provisional value from the store without recording its name in the blocklist: the
// row and its document assignments go and the name leaves the matcher store, but enrichment may propose
// the value again. The row is locked and re-checked, so a value promoted concurrently is refused
// (RetirePromoted) rather than deleted; dropping the standing of a promoted value is Demote's
// operation, and it keeps the row.
func (s *Tag) Retire(ctx context.Context, id int64) (types.RetireStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.RetireNotFound, errs.FromDB(err, "begin retire tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.RetireNotFound, nil
		}
		return types.RetireNotFound, errs.FromDB(err, "lock retired tag")
	}
	if tag.PromotedAt.Valid {
		return types.RetirePromoted, nil
	}

	if err := txQ.DeleteTag(ctx, id); err != nil {
		return types.RetireNotFound, errs.FromDB(err, "retire tag")
	}
	if err := tx.Commit(); err != nil {
		return types.RetireNotFound, errs.FromDB(err, "commit retire tag")
	}

	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		s.logger.Error("", "tag service: remove retired tag %q from store: %v", tag.Name, err)
	}
	s.logger.Info("", "tagquality[%s]: retire %q (reason=human-retire)", analyzer.TagQualityVersion, tag.Name)
	return types.RetireRetired, nil
}

// KBNotSubjectOutcome is what one knowledge-base subject-matter removal decided under the tag row lock:
// the value was removed with its evidence, an operator decision protects it, or the value's existence,
// origin or verdict no longer satisfies the retire condition.
type KBNotSubjectOutcome int

// The three removal outcomes; skipped is the zero value, so an outcome that was never set never reads as a
// removal.
const (
	KBNotSubjectSkipped KBNotSubjectOutcome = iota
	KBNotSubjectRemoved
	KBNotSubjectProtected
)

// RemoveKBNotSubject removes one stored knowledge-base value the judge answered is not a subject matter,
// together with every quality verdict recorded for its name under any policy version: those rows were
// written by the defective retire and should never have existed. The row is locked and the condition is
// re-checked, so a value whose origin or verdict changed under the scan is skipped, and a value carrying
// an operator decision — an acceptance or operator standing — is reported as protected and kept, never
// removed (docs/adr/0013-operator-adjudications-outrank-versioned-verdicts.md). Removal keeps the retire
// semantics: the row and its document assignments go and the name leaves the matcher store, with no
// blocklist entry, so enrichment may propose the value again and a future document judges it fresh.
func (s *Tag) RemoveKBNotSubject(ctx context.Context, id int64) (KBNotSubjectOutcome, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return KBNotSubjectSkipped, errs.FromDB(err, "begin kb not-subject removal")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return KBNotSubjectSkipped, nil
		}
		return KBNotSubjectSkipped, errs.FromDB(err, "lock kb not-subject tag")
	}
	if tag.Origin != tags.TagOriginKB {
		return KBNotSubjectSkipped, nil
	}
	if tag.AcceptedAt.Valid || tag.StandingSource == tags.StandingOperator {
		return KBNotSubjectProtected, nil
	}
	rows, err := txQ.LatestQualityEventsAnyVersionForNames(ctx, []string{tag.Name})
	if err != nil {
		return KBNotSubjectSkipped, errs.FromDB(err, "read kb not-subject verdict")
	}
	if len(rows) == 0 {
		return KBNotSubjectSkipped, nil
	}
	var criteria analyzer.TagQualityCriteria
	if err := json.Unmarshal(rows[0].Criteria, &criteria); err != nil {
		return KBNotSubjectSkipped, nil
	}
	answers, ok := criteria.Result()
	if !ok || !tags.KBNotSubjectRetire(true, answers.SubjectMatter, answers.Defer) {
		return KBNotSubjectSkipped, nil
	}

	if err := txQ.DeleteTag(ctx, id); err != nil {
		return KBNotSubjectSkipped, errs.FromDB(err, "remove kb not-subject tag")
	}
	if _, err := txQ.DeleteQualityEventsByName(ctx, []string{tag.Name}); err != nil {
		return KBNotSubjectSkipped, errs.FromDB(err, "remove kb not-subject evidence")
	}
	if err := tx.Commit(); err != nil {
		return KBNotSubjectSkipped, errs.FromDB(err, "commit kb not-subject removal")
	}

	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		s.logger.Error("", "tag service: remove kb not-subject tag %q from store: %v", tag.Name, err)
	}
	s.logger.Info("", "tagquality[%s]: retire %q (reason=kb_not_subject)", analyzer.TagQualityVersion, tag.Name)
	return KBNotSubjectRemoved, nil
}

// Accept waives one provisional value's review deferral at an operator's request: when the value's latest
// current-version verdict deferred the value and no identity or composition hold still withholds it from
// promotion, accepted_at is stamped so the promotion floor decides instead of the review queue. The waiver
// is durable: a later verdict — a rubric version change or a re-judge — never re-opens the deferral while
// the stamp is set, and only promotion (which consumes it), an operator reject, or an operator retire ends
// it. A value that already carries the stamp is refused as already accepted. The hold refusals exist
// because waiving the deferral alone could not move a held value; a promoted value keeps Demote as its
// path. The row is locked and re-checked, so concurrent promotions and acceptances are refused rather than
// overwritten. The verdict stays in the journal untouched — only the standing stamp records the operator's
// decision.
func (s *Tag) Accept(ctx context.Context, id int64) (types.AcceptStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "begin accept tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.AcceptNotFound, nil
		}
		return types.AcceptNotFound, errs.FromDB(err, "lock accepted tag")
	}
	if tag.PromotedAt.Valid {
		return types.AcceptNotProvisional, nil
	}
	if tag.AcceptedAt.Valid {
		return types.AcceptAlready, nil
	}

	verdicts, err := txQ.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: analyzer.TagQualityVersion,
		TagNames:      []string{tag.Name},
	})
	if err != nil {
		return types.AcceptNotDeferred, errs.FromDB(err, "load accept verdict")
	}
	if len(verdicts) == 0 || !verdicts[0].Outcome.Valid ||
		verdicts[0].Outcome.String != tags.AdmissionDefer.String() {
		return types.AcceptNotDeferred, nil
	}

	held, err := tags.IdentityHeldNamesAnyVersion(ctx, txQ, []string{tag.Name})
	if err != nil {
		return types.AcceptHeld, errs.FromDB(err, "load accept identity hold")
	}
	compositionHeld, err := tags.CompositionHeldNames(ctx, txQ, []string{tag.Name}, analyzer.TagSplitVersion)
	if err != nil {
		return types.AcceptHeld, errs.FromDB(err, "load accept composition hold")
	}
	if _, ok := held[tag.Name]; ok {
		return types.AcceptHeld, nil
	}
	if _, ok := compositionHeld[tag.Name]; ok {
		return types.AcceptHeld, nil
	}

	if err := txQ.AcceptTag(ctx, id); err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "accept tag")
	}
	if err := tx.Commit(); err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "commit accept tag")
	}

	s.logger.Info("", "tagquality[%s]: accept %q (reason=human-accept)",
		analyzer.TagQualityVersion, tag.Name)
	return types.AcceptApplied, nil
}

// Promote promotes one provisional tag and embeds it; already-promoted and not-found cases are reported
// through the status, and reason goes to the audit log. The reason also decides the row's own standing
// provenance: the operator paths keep the promotion through later criteria-version re-judgments, the
// automatic paths stay re-judgeable.
func (s *Tag) Promote(ctx context.Context, id int64, reason string) (database.Tag, types.PromoteStatus, error) {
	tag, err := s.Get(ctx, id)
	if err != nil {
		if errs.KindOf(err) == errs.KindNotFound {
			return database.Tag{}, types.PromoteNotFound, nil
		}
		return database.Tag{}, types.PromoteNotFound, err
	}
	if tag.PromotedAt.Valid {
		return tag, types.PromoteAlreadyPromoted, nil
	}

	promoted, err := s.client.Queries.PromoteTags(ctx, database.PromoteTagsParams{
		StandingSource: tags.StandingSourceForPromoteReason(reason),
		TagIds:         []int64{id},
	})
	if err != nil {
		return tag, types.PromoteNotFound, errs.FromDB(err, "promote tag")
	}
	if promoted == 0 {
		return tag, types.PromoteAlreadyPromoted, nil
	}

	s.encodeAndAddBatch(ctx, []string{tag.Name})
	s.logger.Info("", "tagquality[%s]: promote %q (reason=%s)", analyzer.TagQualityVersion, tag.Name, reason)
	return tag, types.PromotePromoted, nil
}

// Demote withdraws one value's standing so it no longer influences retrieval or consolidation. The value,
// its documents, and its history stay, so promoting the same value again restores it. Seeded values, being
// operator-owned inventory, are refused rather than demoted.
func (s *Tag) Demote(ctx context.Context, id int64, reason string) (database.Tag, types.DemoteStatus, error) {
	tag, err := s.Get(ctx, id)
	if err != nil {
		if errs.KindOf(err) == errs.KindNotFound {
			return database.Tag{}, types.DemoteNotFound, nil
		}
		return database.Tag{}, types.DemoteNotFound, err
	}
	if !tag.PromotedAt.Valid {
		return tag, types.DemoteNotPromoted, nil
	}
	if tag.Seeded {
		return tag, types.DemoteSeeded, nil
	}

	demoted, err := s.client.Queries.DemoteTags(ctx, database.DemoteTagsParams{
		TagIds: []int64{id},
		Reason: reason,
	})
	if err != nil {
		return tag, types.DemoteNotFound, errs.FromDB(err, "demote tag")
	}
	if demoted == 0 {
		return tag, types.DemoteNotPromoted, nil
	}

	// store removal is best-effort like every other tag mutation: retry once to absorb a dropped write, then
	// log; the next promote re-adds the name and a matcher restart rebuilds the store from the table, so
	// even a persistent outage converges
	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		if retryErr := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); retryErr != nil {
			s.logger.Error("", "tag service: remove demoted tag %q from store: %v", tag.Name, retryErr)
		}
	}
	s.logger.Info("", "tagquality[%s]: demote %q (reason=%s rule_set=decision-%s)",
		analyzer.TagQualityVersion, tag.Name, reason, tags.DecisionRuleSetVersion)
	return tag, types.DemoteDemoted, nil
}

// clearRestoredJudgeRows removes demotion stamps and the current-version judge rows a restore clears: the
// quality verdicts and the composition judgments, never operator rows. It returns how many stamps it
// cleared, so a caller can distinguish a vanished row from a cleared one. The caller owns the transaction
// and the surrounding locks.
func clearRestoredJudgeRows(ctx context.Context, q *database.Queries, ids []int64, names []string) (int64, error) {
	cleared, err := q.ClearDemotionStamps(ctx, database.ClearDemotionStampsParams{
		TagIds:  ids,
		Reasons: tags.VerdictDemotionReasons,
	})
	if err != nil {
		return 0, errs.FromDB(err, "clear demotion stamps")
	}
	if _, err := q.DeleteCurrentQualityVerdicts(ctx, database.DeleteCurrentQualityVerdictsParams{
		Names:         names,
		PolicyVersion: analyzer.TagQualityVersion,
	}); err != nil {
		return 0, errs.FromDB(err, "delete restored verdicts")
	}
	stored := make([]string, 0, len(names))
	for _, name := range names {
		stored = append(stored, tags.StoredName(name))
	}
	if _, err := q.DeleteCurrentCompositionJudgments(ctx, database.DeleteCurrentCompositionJudgmentsParams{
		Candidates:      stored,
		CriteriaVersion: analyzer.TagSplitVersion,
	}); err != nil {
		return 0, errs.FromDB(err, "delete restored composition judgments")
	}
	return cleared, nil
}

// Restore clears one rule-driven demotion: the stamps are removed and the current-version judge rows —
// quality verdicts and composition judgments, never operator rows — are deleted, so the value returns to
// plain provisional standing with no demoted badge and the caller's re-judge task decides it fresh under
// the current rules. The re-judge is enqueued before the transaction commits, so a failed enqueue rolls it
// back instead of leaving a value restored with no fresh judgment. Mass-decay and operator demotions are
// refused — no rule re-derives them — and a promoted value has no demotion to clear. The row is locked, so
// a concurrent promotion or restore is refused rather than overwritten.
func (s *Tag) Restore(ctx context.Context, id int64, enqueue func() error) (types.RestoreStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.RestoreNotFound, errs.FromDB(err, "begin restore tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.RestoreNotFound, nil
		}
		return types.RestoreNotFound, errs.FromDB(err, "lock restored tag")
	}
	if tag.PromotedAt.Valid {
		return types.RestoreNotDemoted, nil
	}
	if !slices.Contains(tags.VerdictDemotionReasons, tag.DemotedReason.String) {
		return types.RestoreNotApplicable, nil
	}

	cleared, err := clearRestoredJudgeRows(ctx, txQ, []int64{id}, []string{tag.Name})
	if err != nil {
		return types.RestoreNotFound, err
	}
	if cleared == 0 {
		return types.RestoreNotDemoted, nil
	}
	if err := enqueue(); err != nil {
		return types.RestoreNotFound, err
	}
	if err := tx.Commit(); err != nil {
		return types.RestoreNotFound, errs.FromDB(err, "commit restore tag")
	}

	s.logger.Info("", "tagquality[%s]: restore %q (reason=human-restore)",
		analyzer.TagQualityVersion, tag.Name)
	return types.RestoreApplied, nil
}

// RestoreVerdictDemoted restores up to maxRows currently demoted values whose reason is rule-driven and
// reports how many matching values are still waiting, so one call is bounded like every other re-judge
// worklist and the operator repeats it to drain the backlog. The selected rows are locked, their stamps
// and current-version judge rows are cleared in one transaction, and the caller's enqueue runs before the
// commit so a failed enqueue rolls the whole batch back. Values demoted by mass decay or by an operator are
// never selected.
func (s *Tag) RestoreVerdictDemoted(ctx context.Context, maxRows int, enqueue func([]int64) error) (int, int64, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, errs.FromDB(err, "begin restore verdict-demoted tags")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	total, err := txQ.CountVerdictDemotedTags(ctx, tags.VerdictDemotionReasons)
	if err != nil {
		return 0, 0, errs.FromDB(err, "count verdict-demoted tags")
	}
	rows, err := txQ.ListVerdictDemotedTagsForUpdate(ctx, database.ListVerdictDemotedTagsForUpdateParams{
		Reasons: tags.VerdictDemotionReasons,
		MaxRows: int32(maxRows),
	})
	if err != nil {
		return 0, 0, errs.FromDB(err, "lock verdict-demoted tags")
	}
	if len(rows) == 0 {
		return 0, 0, nil
	}

	ids := make([]int64, 0, len(rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		names = append(names, row.Name)
	}
	if _, err := clearRestoredJudgeRows(ctx, txQ, ids, names); err != nil {
		return 0, 0, err
	}
	if err := enqueue(ids); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, errs.FromDB(err, "commit restore verdict-demoted tags")
	}

	remaining := max(total-int64(len(rows)), 0)
	s.logger.Info("", "tagquality[%s]: restore %d verdict-demoted tags (remaining=%d)",
		analyzer.TagQualityVersion, len(rows), remaining)
	return len(rows), remaining, nil
}

// nameFilterPattern builds the ILIKE pattern for a name-contains filter; empty text leaves the name
// dimension unfiltered, which the queries' empty-pattern guard expects.
func nameFilterPattern(text string) string {
	if text == "" {
		return ""
	}
	return database.LikeContains(text)
}

// ListDeleted pages the deleted-tag blocklist by name substring with its total count; LIKE wildcards
// in the text are matched literally.
func (s *Tag) ListDeleted(ctx context.Context, text string, limit, offset int32) ([]database.DeletedTag, int64, error) {
	pattern := nameFilterPattern(text)
	rows, err := s.client.Queries.ListDeletedTags(ctx, database.ListDeletedTagsParams{
		NamePattern: pattern,
		PageLimit:   limit,
		PageOffset:  offset,
	})
	if err != nil {
		return nil, 0, errs.FromDB(err, "list deleted tags")
	}
	total, err := s.client.Queries.CountDeletedTags(ctx, pattern)
	if err != nil {
		return nil, 0, errs.FromDB(err, "count deleted tags")
	}
	return rows, total, nil
}

// RestoreDeleted clears a deleted-tag record and recreates the blocked tag through Create.
func (s *Tag) RestoreDeleted(ctx context.Context, name string) (database.DeletedTag, error) {
	row, err := s.client.Queries.GetDeletedTag(ctx, name)
	if err != nil {
		return database.DeletedTag{}, errs.FromDB(err, "restore deleted tag")
	}
	if _, err := s.Create(ctx, []string{row.Name}, tags.StandingOperator); err != nil {
		return row, err
	}
	if err := s.client.Queries.DeleteDeletedTag(ctx, name); err != nil {
		return row, errs.FromDB(err, "restore deleted tag")
	}
	return row, nil
}

// RemoveFromStore drops the names from the matcher store's embeddings.
func (s *Tag) RemoveFromStore(ctx context.Context, names []string) error {
	return s.embedder.RemoveFromStore(ctx, names)
}

func (s *Tag) encodeAndAddBatch(ctx context.Context, names []string) {
	if err := s.embedder.AddToStore(ctx, names); err != nil {
		s.logger.Error("", "tag service: add to store: %v", err)
	}
}

// SiblingSnapshot is the latest measurement run's containment readings with the run identity they came from;
// Absent marks the zero-data state (no measurement run yet), where the list is empty by definition rather
// than a store with no siblings.
type SiblingSnapshot struct {
	RunID      string
	SnapshotAt time.Time
	Absent     bool
	Readings   []tags.Sibling
}

// ListSiblings returns the latest measurement run's containment readings for the review surface, the
// review band first so the pairs a human should weigh come before the firm ones. The filter text keeps
// only the pairs whose either name contains it, case-insensitively; empty text keeps every pair. Only
// the run's overlap records are read and, under the current cuts, nothing is written.
func (s *Tag) ListSiblings(ctx context.Context, text string) (SiblingSnapshot, error) {
	snap, err := tags.NewStore(s.client.Queries).SiblingWorklist(ctx)
	if err != nil {
		return SiblingSnapshot{}, errs.FromDB(err, "list sibling readings")
	}

	out := SiblingSnapshot{Absent: snap.Absent, Readings: snap.Worklists.Siblings}
	if !snap.Absent {
		out.RunID = snap.RunID.String()
		out.SnapshotAt = snap.SnapshotAt
	}
	out.Readings = slices.DeleteFunc(out.Readings, func(pair tags.Sibling) bool {
		return !siblingNameMatches(pair, text)
	})
	sort.SliceStable(out.Readings, func(i, j int) bool { return out.Readings[i].Gray && !out.Readings[j].Gray })
	return out, nil
}

// siblingNameMatches reports whether either name in the pair contains text, case-insensitively; empty
// text matches every pair.
func siblingNameMatches(pair tags.Sibling, text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(strings.ToLower(pair.A), lower) || strings.Contains(strings.ToLower(pair.B), lower)
}
