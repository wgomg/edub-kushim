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

// factsOnly reports whether the filter leaves only the fact dimensions the SQL query applies — the name
// pattern and ordering — so an unfiltered page can be sliced in SQL without classifying the queue.
func (f ProvisionalFilter) factsOnly() bool {
	return f.SubjectMatter == "" && f.Dimension == "" && f.PersonClass == "" &&
		f.Atomic == "" && f.NotFormGenre == "" && f.Defer == "" &&
		f.Verdict == "" && len(f.States) == 0
}

// ProvisionalPage is one classified page of the provisional review queue: its classified rows, the filtered
// total, the requested per-state facet counts and the journal detail the rows carry (pending identity
// counts, identity holds, composition holds and the latest composition event per row). One classified
// scan produces all of it, so the handler enriches the page without re-reading the journals.
type ProvisionalPage struct {
	Rows   []ProvisionalTag
	Total  int64
	Facets map[string]int64

	journals provisionalJournals
}

// PendingIdentity returns how many identity events for the named page row are still awaiting judgement.
func (p ProvisionalPage) PendingIdentity(name string) int64 {
	return p.journals.pending[name]
}

// IdentityHold returns the named row's identity hold detail; the zero value means the row carries no hold.
func (p ProvisionalPage) IdentityHold(name string) tags.IdentityHold {
	return p.journals.held[name]
}

// CompositionHold returns the reason the named row's latest composition verdict withholds promotion, empty
// when the row carries no composition hold.
func (p ProvisionalPage) CompositionHold(name string) string {
	return p.journals.compositionHeld[name]
}

// CompositionEvent returns the named row's latest composition journal event; ok is false when none is
// recorded.
func (p ProvisionalPage) CompositionEvent(name string) (ProvisionalCompositionEvent, bool) {
	event, ok := p.journals.compositionEvents[name]
	return event, ok
}

// ListProvisional pages the not-yet-promoted tags with their live document counts, keeping only the rows
// matching the filter, and returns the filtered total plus the per-state facets when requested. Floor is the
// recurrence floor the floor_reached state compares live mass against; a zero floor makes that state match
// every qualifying demotion. An unfiltered page is sliced and counted in SQL, and only its rows are
// classified, journal-read and document-counted; a filtered or faceted request classifies the fact base set
// in Go, reading the journals for the whole set only when a journal-backed state or facets need them and
// counting documents only for the page rows.
func (s *Tag) ListProvisional(ctx context.Context, filter ProvisionalFilter, floor int64, limit, offset int32, facets bool) (ProvisionalPage, error) {
	if !facets && filter.factsOnly() {
		return s.listProvisionalFactsPage(ctx, filter, floor, limit, offset)
	}
	scan, err := s.scanProvisional(ctx, filter, floor, limit, offset, facets)
	if err != nil {
		return ProvisionalPage{}, err
	}
	return s.provisionalPage(ctx, scan.pageFacts, scan.journals, scan.journalFlags, floor, scan.total, scan.facets)
}

// provisionalScan is one classified pass over the queue's stored facts: the filtered total, the requested
// facet counts, the fact rows selected for the page and the journal bundle the classification consumed.
type provisionalScan struct {
	total        int64
	facets       map[string]int64
	pageFacts    []database.ListProvisionalTagFactsRow
	journals     provisionalJournals
	journalFlags bool
}

// scanProvisional classifies the base set once and returns the filtered total, the per-state facets when
// requested and the fact rows of the requested page. The journal bundle is read for the whole base set only
// when a journal-backed state or facets need it, so a scan whose journal gate stays closed — criteria,
// verdict or non-journal state filters — leaves the page's holds to the page build. A non-positive limit
// selects no page rows while still computing the totals.
func (s *Tag) scanProvisional(ctx context.Context, filter ProvisionalFilter, floor int64, limit, offset int32, facets bool) (provisionalScan, error) {
	scan := provisionalScan{journalFlags: facets || needsJournalFlags(filter.States)}
	if facets {
		scan.facets = make(map[string]int64, len(provisionalStates))
	}
	facts, err := s.client.Queries.ListProvisionalTagFacts(ctx, database.ListProvisionalTagFactsParams{
		PolicyVersion:  analyzer.TagQualityVersion,
		NeedsLiveCount: needsLiveCount(filter.States, facets),
		NamePattern:    nameFilterPattern(filter.NameContains),
		OldestFirst:    filter.OldestFirst,
	})
	if err != nil {
		return provisionalScan{}, errs.FromDB(err, "read provisional tags")
	}
	if scan.journalFlags && len(facts) > 0 {
		scan.journals, err = s.readProvisionalJournals(ctx, factNames(facts))
		if err != nil {
			return provisionalScan{}, err
		}
	}

	start := max(int(offset), 0)
	end := start + max(int(limit), 0)
	for _, fact := range facts {
		if !matchesProvisionalCriteria(fact, filter) {
			continue
		}
		row := classifyProvisionalRow(fact, scan.journals, floor, scan.journalFlags)
		if facets {
			for _, state := range provisionalStates {
				if state.match(row) {
					scan.facets[state.value]++
				}
			}
		}
		if !matchesProvisionalVerdict(row, filter.Verdict) || !matchesProvisionalStates(row, filter.States) {
			continue
		}
		if int(scan.total) >= start && int(scan.total) < end {
			scan.pageFacts = append(scan.pageFacts, fact)
		}
		scan.total++
	}
	return scan, nil
}

// provisionalPage builds the classified page from the selected fact rows, reading the page's journal bundle
// unless the scan already read it and fetching document counts for the page ids only.
func (s *Tag) provisionalPage(ctx context.Context, facts []database.ListProvisionalTagFactsRow, journals provisionalJournals, journalFlags bool, floor, total int64, facets map[string]int64) (ProvisionalPage, error) {
	page := ProvisionalPage{Total: total, Facets: facets}
	if len(facts) == 0 {
		return page, nil
	}
	var err error
	if !journalFlags {
		journals, err = s.readProvisionalJournals(ctx, factNames(facts))
		if err != nil {
			return ProvisionalPage{}, err
		}
	}
	counts, err := s.provisionalDocumentCounts(ctx, facts)
	if err != nil {
		return ProvisionalPage{}, err
	}
	page.Rows = classifyProvisionalPage(facts, counts, journals, floor)
	page.journals = journals
	return page, nil
}

// listProvisionalFactsPage serves a page whose only filter dimensions are facts the SQL query applies (the
// name pattern and ordering): no Go rule filter can drop a row, so SQL slices the exact page and counts the
// total, and only the page rows are journal-read, document-counted and classified.
func (s *Tag) listProvisionalFactsPage(ctx context.Context, filter ProvisionalFilter, floor int64, limit, offset int32) (ProvisionalPage, error) {
	pattern := nameFilterPattern(filter.NameContains)
	total, err := s.client.Queries.CountProvisionalTagsMatching(ctx, pattern)
	if err != nil {
		return ProvisionalPage{}, errs.FromDB(err, "count provisional tags")
	}
	if limit <= 0 {
		return ProvisionalPage{Total: total}, nil
	}
	facts, err := s.client.Queries.ListProvisionalTagFacts(ctx, database.ListProvisionalTagFactsParams{
		PolicyVersion:  analyzer.TagQualityVersion,
		NeedsLiveCount: false,
		NamePattern:    pattern,
		OldestFirst:    filter.OldestFirst,
		PageLimit:      int64(limit),
		PageOffset:     int64(max(int(offset), 0)),
	})
	if err != nil {
		return ProvisionalPage{}, errs.FromDB(err, "list provisional tags")
	}
	return s.provisionalPage(ctx, facts, provisionalJournals{}, false, floor, total, nil)
}

// provisionalDocumentCounts reads the live document counts for one page's tag ids; a tag without a live
// document link has no row and reads zero.
func (s *Tag) provisionalDocumentCounts(ctx context.Context, facts []database.ListProvisionalTagFactsRow) (map[int64]int64, error) {
	ids := make([]int64, len(facts))
	for i, fact := range facts {
		ids[i] = fact.ID
	}
	rows, err := s.client.Queries.DocumentCountsForTagIDs(ctx, ids)
	if err != nil {
		return nil, errs.FromDB(err, "provisional document counts")
	}
	counts := make(map[int64]int64, len(rows))
	for _, row := range rows {
		counts[row.TagID] = row.DocumentCount
	}
	return counts, nil
}

// CountProvisional counts the not-yet-promoted tags that match the filter and, when facet counts are
// requested, also counts them for every review state under the same name and rubric constraints; the
// filter's States are ignored for the facet counts so the review menu can show how many entries each
// unselected value would add, and facets are nil when not requested. Floor is the recurrence floor the
// floor_reached state and its facet compare live mass against; a zero floor matches every qualifying
// demotion.
func (s *Tag) CountProvisional(ctx context.Context, filter ProvisionalFilter, floor int64, facets bool) (int64, map[string]int64, error) {
	scan, err := s.scanProvisional(ctx, filter, floor, 0, 0, facets)
	if err != nil {
		return 0, nil, err
	}
	return scan.total, scan.facets, nil
}

// CountProvisionalTotal reports the size of the unfiltered provisional review queue without computing facets
// or per-tag quality events; it is the badge count for surfaces that only need the queue size.
func (s *Tag) CountProvisionalTotal(ctx context.Context) (int64, error) {
	count, err := s.client.Queries.CountProvisionalTagsMatching(ctx, "")
	if err != nil {
		return 0, errs.FromDB(err, "count provisional tags total")
	}
	return count, nil
}

// needsJournalFlags reports whether any selected review state is derived from the identity or composition
// journals, so the classifier can skip those journal batch reads for the verdict-only and demoted state
// filters.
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

// needsLiveCount reports whether the facts scan reads the live mass: facets need it for the floor-reached
// facet, and a selected floor_reached state needs it for the state membership and the narrowed total.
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
