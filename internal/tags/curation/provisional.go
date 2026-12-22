package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
)

// ProvisionalTag is one classified row of the provisional review queue: the stored facts the queue reads —
// the tag row, the latest verdict's rubric answers and the live document count — plus every decision the
// pinned Go rules derive from them. The queue queries return facts only, so this package is the single
// owner of the queue's outcome class, hold flags, state memberships and facet counts.
type ProvisionalTag struct {
	ID             int64
	Name           string
	CreatedAt      time.Time
	DocumentCount  int64
	DemotedAt      sql.NullTime
	DemotedReason  sql.NullString
	AcceptedAt     sql.NullTime
	StandingSource string

	// OutcomeClass is the admission class the pinned rules derive from the latest rubric answers — admit,
	// defer or reject; NoVerdict marks a tag with no verdict row under the policy version, whose class
	// reads reject through the rule's absence-of-evidence leg, and Accepted marks an operator acceptance
	// stamp.
	OutcomeClass string
	NoVerdict    bool
	Accepted     bool

	// Journal-derived flags: true only when the journal maps were read and the row carries the condition,
	// so a gated-off classification leaves every one of them false.
	IdentityPending   bool
	IdentityHold      bool
	SplitHold         bool
	Degraded          bool
	CompositionBlocks bool

	// State memberships the review-state filter and the facet counts read, one per provisionalStates entry;
	// the zero value carries none of them. FloorReached is the recovery flag the response serves, derived from
	// the live document count; the state vocabulary reads the gated live mass instead.
	Admitted      bool
	Deferred      bool
	Rejected      bool
	Demoted       bool
	FloorReached  bool
	NeedsDecision bool
	Unblocked     bool

	// effectiveClass is the verdict class after an active operator acceptance resolves a deferral to admit,
	// the class the legacy verdict filter compares against.
	effectiveClass string

	// floorEligible is the demotion predicate FloorReached and floorReachedState share, computed once by
	// classifyProvisionalRow; the page builder applies the page row's document count to it.
	floorEligible bool

	// floorReachedState is the floor_reached state membership: the same predicate as FloorReached over the
	// gated live mass the state arm and the facet compare, which reads zero when the gate is closed.
	floorReachedState bool
}

// provisionalJournals is the batch journal read the queue classification consumes and ProvisionalPage
// serves as the page's detail: the pending identity counts, the identity holds, the current-version
// composition holds and the latest any-version composition event per candidate, all keyed by candidate
// name. A zero bundle means the reads were gated off and every journal-derived flag stays false.
type provisionalJournals struct {
	pending           map[string]int64
	held              map[string]tags.IdentityHold
	compositionHeld   map[string]string
	compositionEvents map[string]ProvisionalCompositionEvent
}

// ProvisionalCompositionEvent is one candidate's latest any-version composition journal row: the recorded
// reason, disposition and reading source the action class reads, plus the raw recorded parts a split or an
// apply-alongside keep carries.
type ProvisionalCompositionEvent struct {
	Reason      string
	Disposition tags.CompositionDisposition
	Reading     string
	Parts       json.RawMessage
}

// provisionalStates is the canonical state vocabulary the queue's state filter accepts, in the order the
// review menu offers it: the verdict classes first, then the journal-backed blockers, and then the derived
// worklist classes; each entry pairs a value with the predicate deciding whether a classified row carries
// it, so the accepted values, the filter and the facet map cannot drift apart.
type provisionalState struct {
	value string
	match func(ProvisionalTag) bool
}

var provisionalStates = []provisionalState{
	{"no_verdict", func(row ProvisionalTag) bool { return row.NoVerdict }},
	{"admitted", func(row ProvisionalTag) bool { return row.Admitted }},
	{"deferred", func(row ProvisionalTag) bool { return row.Deferred }},
	{"rejected", func(row ProvisionalTag) bool { return row.Rejected }},
	{"accepted", func(row ProvisionalTag) bool { return row.Accepted }},
	{"identity_pending", func(row ProvisionalTag) bool { return row.IdentityPending }},
	{"identity_hold", func(row ProvisionalTag) bool { return row.IdentityHold }},
	{"split_hold", func(row ProvisionalTag) bool { return row.SplitHold }},
	{"degraded", func(row ProvisionalTag) bool { return row.Degraded }},
	{"demoted", func(row ProvisionalTag) bool { return row.Demoted }},
	{"floor_reached", func(row ProvisionalTag) bool { return row.floorReachedState }},
	{"needs_decision", func(row ProvisionalTag) bool { return row.NeedsDecision }},
	{"unblocked", func(row ProvisionalTag) bool { return row.Unblocked }},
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

// classifyProvisionalPage classifies the page's fact rows with their live document counts and the journal
// bundle, so the response flags carry the holds and the recurrence floor; the journal bundle must cover the
// fact rows' names, as the page build guarantees.
func classifyProvisionalPage(facts []database.ListProvisionalTagFactsRow, counts map[int64]int64, journals provisionalJournals, floor int64) []ProvisionalTag {
	page := make([]ProvisionalTag, len(facts))
	for i, fact := range facts {
		row := classifyProvisionalRow(fact, journals, floor, true)
		row.DocumentCount = counts[fact.ID]
		row.FloorReached = row.floorEligible && row.DocumentCount >= floor
		page[i] = row
	}
	return page
}

// classifyProvisionalRow turns one fact row into its classified queue row: the outcome class comes from
// admission.DecisionFromStored re-run over the stored rubric answers, the acceptance-resolved class from
// tags.WithAcceptance, the hold flags from the journal bundle, and the state memberships from the same
// predicates the provisionalStates vocabulary defines. journalFlags false means the journal maps were gated
// off, so every journal-derived flag reads false and no detail is attached; the page builder applies the
// live document count to the floor predicate it records.
func classifyProvisionalRow(f database.ListProvisionalTagFactsRow, journals provisionalJournals, floor int64, journalFlags bool) ProvisionalTag {
	decision := admission.DecisionFromStored(f.Criteria, f.Pass, tags.AdmissionFeatures{})
	acceptedAt := time.Time{}
	if f.AcceptedAt.Valid {
		acceptedAt = f.AcceptedAt.Time
	}
	effective := tags.WithAcceptance(decision, acceptedAt)

	row := ProvisionalTag{
		ID:             f.ID,
		Name:           f.Name,
		CreatedAt:      f.CreatedAt.Time,
		DemotedAt:      f.DemotedAt,
		DemotedReason:  f.DemotedReason,
		AcceptedAt:     f.AcceptedAt,
		StandingSource: f.StandingSource,
		NoVerdict:      f.NoVerdict,
		OutcomeClass:   decision.Outcome.String(),
		Accepted:       f.AcceptedAt.Valid,
		effectiveClass: effective.Outcome.String(),
	}

	row.IdentityPending = journalFlags && journals.pending[row.Name] > 0
	_, held := journals.held[row.Name]
	row.IdentityHold = journalFlags && held
	_, splitHeld := journals.compositionHeld[row.Name]
	row.SplitHold = journalFlags && splitHeld
	event, hasEvent := journals.compositionEvents[row.Name]
	degradedUnversioned := journalFlags && hasEvent && event.Reason == tags.CompositionReasonJudgeUnavailable
	if journalFlags && hasEvent {
		row.CompositionBlocks = tags.CompositionActionFor(event.Disposition, event.Reason, event.Reading) != ""
	}
	row.Degraded = degradedUnversioned && !row.SplitHold

	demoted := f.DemotedAt.Valid
	keptDemoted := f.KeptDemotedAt.Valid
	operatorDemotion := f.DemotedReason.Valid && f.DemotedReason.String == tags.DemotionOperator
	row.Admitted = !row.NoVerdict && !row.Accepted && row.OutcomeClass == tags.AdmissionAdmit.String()
	row.Deferred = !row.NoVerdict && !row.Accepted && row.OutcomeClass == tags.AdmissionDefer.String()
	row.Rejected = !row.NoVerdict && !row.Accepted && row.OutcomeClass == tags.AdmissionReject.String()
	row.Demoted = demoted
	row.floorEligible = demoted && !row.Accepted && !row.NoVerdict && row.OutcomeClass == tags.AdmissionDefer.String() &&
		!row.IdentityHold && !row.SplitHold && !keptDemoted && !operatorDemotion
	row.floorReachedState = row.floorEligible && f.LiveCount >= floor
	row.NeedsDecision = !row.NoVerdict && !row.Accepted && row.OutcomeClass == tags.AdmissionDefer.String() &&
		!demoted && !row.IdentityHold && !row.CompositionBlocks
	row.Unblocked = (row.Admitted || row.Accepted) && !row.IdentityPending && !row.IdentityHold &&
		!row.SplitHold && !degradedUnversioned && !demoted
	return row
}

// readProvisionalJournals reads the journal bundle the queue classification consumes and ProvisionalPage
// serves as the page's detail, for names: the pending identity counts, the stamp-agnostic identity holds,
// the current-version composition holds and the latest any-version composition event per candidate. Every
// map is keyed like the stored candidate name; names without an entry are absent. The reads run in parallel
// and any failure is returned instead of partially classifying the queue.
func (s *Tag) readProvisionalJournals(ctx context.Context, names []string) (provisionalJournals, error) {
	var (
		journals provisionalJournals
		errs     [4]error
		wg       sync.WaitGroup
	)
	wg.Go(func() {
		journals.pending, errs[0] = s.PendingIdentityCounts(ctx, names)
	})
	wg.Go(func() {
		journals.held, errs[1] = s.IdentityHeldNamesAnyVersion(ctx, names)
	})
	wg.Go(func() {
		journals.compositionHeld, _, errs[2] = tags.CompositionReview(ctx, s.client.Queries, names, analyzer.TagSplitVersion)
	})
	wg.Go(func() {
		journals.compositionEvents, errs[3] = s.latestProvisionalCompositionEvents(ctx, names)
	})
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return provisionalJournals{}, err
		}
	}
	return journals, nil
}

// latestProvisionalCompositionEvents reads the latest any-version composition event per candidate, keeping
// the recorded reason, disposition, reading source and raw parts the action class and the review surface
// read.
func (s *Tag) latestProvisionalCompositionEvents(ctx context.Context, names []string) (map[string]ProvisionalCompositionEvent, error) {
	rows, err := s.client.Queries.LatestCompositionEventsForNames(ctx, names)
	if err != nil {
		return nil, errs.FromDB(err, "latest composition events")
	}
	events := make(map[string]ProvisionalCompositionEvent, len(rows))
	for _, row := range rows {
		events[row.Candidate] = ProvisionalCompositionEvent{
			Reason:      row.Reason,
			Disposition: tags.CompositionDisposition(row.Disposition),
			Reading:     tags.ReadingSource(row.Reading),
			Parts:       row.Parts,
		}
	}
	return events, nil
}

// factNames collects the names of one fact page in order.
func factNames(facts []database.ListProvisionalTagFactsRow) []string {
	names := make([]string, len(facts))
	for i, fact := range facts {
		names[i] = fact.Name
	}
	return names
}

// matchesProvisionalCriteria reports whether the row's stored rubric answers match the filter's criteria
// dimensions: each criterion compares the stored answer — 'true', 'false' or 'absent' when the key is
// missing — against the filter's expected state, an empty expectation leaving that dimension unfiltered.
// Missing or unparseable answers read as absent.
func matchesProvisionalCriteria(fact database.ListProvisionalTagFactsRow, filter ProvisionalFilter) bool {
	var criteria analyzer.TagQualityCriteria
	if len(fact.Criteria) > 0 {
		if err := json.Unmarshal(fact.Criteria, &criteria); err != nil {
			criteria = analyzer.TagQualityCriteria{}
		}
	}
	return matchesCriteriaState(filter.SubjectMatter, criteriaBoolState(criteria.SubjectMatter)) &&
		matchesCriteriaState(filter.Dimension, criteriaBoolState(criteria.Dimension)) &&
		matchesCriteriaState(filter.PersonClass, criteriaPersonClassState(criteria.PersonClass)) &&
		matchesCriteriaState(filter.Atomic, criteriaBoolState(criteria.Atomic)) &&
		matchesCriteriaState(filter.NotFormGenre, criteriaBoolState(criteria.NotFormGenre)) &&
		matchesCriteriaState(filter.Defer, criteriaBoolState(criteria.Defer))
}

// matchesCriteriaState reports whether one stored answer satisfies one filter dimension.
func matchesCriteriaState(expected, actual string) bool {
	return expected == "" || expected == actual
}

// criteriaBoolState renders one stored boolean rubric answer as the filter's state vocabulary: 'absent'
// when the key is missing, otherwise 'true' or 'false'.
func criteriaBoolState(value *bool) string {
	if value == nil {
		return "absent"
	}
	if *value {
		return "true"
	}
	return "false"
}

// criteriaPersonClassState renders the stored person-class answer: 'absent' when the key is missing,
// otherwise the recorded class value.
func criteriaPersonClassState(value *string) string {
	if value == nil {
		return "absent"
	}
	return *value
}

// matchesProvisionalVerdict reports whether the row matches the verdict filter: empty matches every
// row, 'none' the rows without a verdict under the policy version, and any class the verdict rows whose
// acceptance-resolved class equals it.
func matchesProvisionalVerdict(row ProvisionalTag, verdict string) bool {
	if verdict == "" {
		return true
	}
	if verdict == "none" {
		return row.NoVerdict
	}
	return !row.NoVerdict && row.effectiveClass == verdict
}

// matchesProvisionalStates reports whether the row matches the state filter: an empty list matches every
// row, and the listed values combine as alternatives.
func matchesProvisionalStates(row ProvisionalTag, states []string) bool {
	if len(states) == 0 {
		return true
	}
	for _, state := range provisionalStates {
		if slices.Contains(states, state.value) && state.match(row) {
			return true
		}
	}
	return false
}
