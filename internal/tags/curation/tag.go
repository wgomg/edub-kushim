// Package curation is the tag store's human-facing operations: reading and searching the vocabulary,
// creating tags through the deterministic identity plan, renaming, deleting with blocklist bookkeeping,
// promoting provisional tags, managing deleted-tag records, and keeping the matcher's embedding store
// in sync with the tags table. It is the single owner of the tag-store invariants; the pipeline side
// applies its writes through this package; consolidation flows are documented in
// docs/developer-guide/consolidation.md.
package curation

import (
	"context"
	"slices"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
)

// DeletedTagKindBlocked records an operator deletion in the deleted_tag blocklist.
const DeletedTagKindBlocked = "blocked"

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
	{"floor_reached", func(row database.CountProvisionalTagsRow) int64 { return row.FloorReached }},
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
// rows matching the filter. Floor is the recurrence floor the floor_reached state compares live mass
// against; a zero floor makes that state match every qualifying demotion, and the live-mass read runs
// only when that state is selected.
func (s *Tag) ListProvisional(ctx context.Context, filter ProvisionalFilter, floor int64, limit, offset int32) ([]database.ListProvisionalTagsWithDocumentCountRow, error) {
	tags, err := s.client.Queries.ListProvisionalTagsWithDocumentCount(ctx, database.ListProvisionalTagsWithDocumentCountParams{
		PolicyVersion:          analyzer.TagQualityVersion,
		States:                 filter.States,
		OperatorReason:         tags.DemotionOperator,
		Floor:                  floor,
		NeedsLiveCount:         needsLiveCount(filter.States, false),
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

// CountProvisional counts the not-yet-promoted tags that match the filter and, when facet counts are
// requested, also counts them for every review state under the same name and rubric constraints; the
// filter's States are ignored for the facet counts so the review menu can show how many entries each
// unselected value would add, and facets are nil when not requested. Floor is the recurrence floor the
// floor_reached state and its facet compare live mass against; a zero floor matches every qualifying
// demotion.
func (s *Tag) CountProvisional(ctx context.Context, filter ProvisionalFilter, floor int64, facets bool) (int64, map[string]int64, error) {
	row, err := s.client.Queries.CountProvisionalTags(ctx, database.CountProvisionalTagsParams{
		PolicyVersion:          analyzer.TagQualityVersion,
		States:                 filter.States,
		OperatorReason:         tags.DemotionOperator,
		Floor:                  floor,
		JournalFlags:           facets || needsJournalFlags(filter.States),
		NeedsLiveCount:         needsLiveCount(filter.States, facets),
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

// CountProvisionalTotal reports the size of the unfiltered provisional review queue without computing facets
// or per-tag quality events; it is the badge count for surfaces that only need the queue size.
func (s *Tag) CountProvisionalTotal(ctx context.Context) (int64, error) {
	count, err := s.client.Queries.CountProvisionalTagsTotal(ctx)
	if err != nil {
		return 0, errs.FromDB(err, "count provisional tags total")
	}
	return count, nil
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
			"needs_decision", "unblocked", "floor_reached":
			return true
		}
	}
	return false
}

// needsLiveCount reports whether the live mass is read: the list query needs it when the floor_reached
// state is selected, and the count query needs it for the floor-reached facet when facets are requested
// and for the narrowed total when that state is selected.
func needsLiveCount(states []string, facets bool) bool {
	if facets {
		return true
	}
	return slices.Contains(states, "floor_reached")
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

// LatestIdentityPairsForNames returns, per name, the latest decided same-intent pair under the current
// rule set — partner label, judged relation and canonical winner label — for the review surface; names
// without a decided judged pair are absent.
func (s *Tag) LatestIdentityPairsForNames(ctx context.Context, names []string) (map[string]tags.IdentityPair, error) {
	pairs, err := tags.LatestIdentityPairsForNames(ctx, s.client.Queries, names)
	if err != nil {
		return nil, errs.FromDB(err, "latest identity pairs")
	}
	return pairs, nil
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
