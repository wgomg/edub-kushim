package tags

import (
	"time"

	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/types"
)

// AdmissionOutcome is how the pinned rule set disposes of one candidate.
// Reject drops it, defer sends it to review, and admit keeps it; defer and
// admit both leave the candidate provisional, told apart only by the
// promotion path.
type AdmissionOutcome int

// The three dispositions; reject is the zero value, so an outcome that
// was never set reads as a rejection.
const (
	AdmissionReject AdmissionOutcome = iota
	AdmissionDefer
	AdmissionAdmit
)

// String names the outcome for the audit logs.
func (o AdmissionOutcome) String() string {
	switch o {
	case AdmissionReject:
		return "reject"
	case AdmissionDefer:
		return "defer"
	case AdmissionAdmit:
		return "admit"
	default:
		return "unknown"
	}
}

// AdmissionFeatures is the evidence the admission decision reads for one candidate: the judge's rubric
// answers plus its abstention, the parts pass's stamped dimension verdict, the composition gate's keep
// decision, and the deterministic signals the emission context supplies. A boolean feature the caller
// cannot establish stays false and never counts as failing — absence of evidence is not evidence; an empty
// PersonClass instead defers to review, never licensing a rejection.
type AdmissionFeatures struct {
	SubjectMatter   bool
	Dimension       bool
	PersonClass     string
	Atomic          bool
	NotFormGenre    bool
	JudgeDefer      bool
	CategoryOther   bool
	NoAnchor        bool
	CompositionKept bool
}

// The reasons an admission decision carries into the logs: a judge abstention, a candidate judged neither
// subject matter nor a dimension (the definition's drop leg, §3.6), a documented individual's name (the
// people facet), a non-real or undecided person reading held for review, two or more failing signals, a
// failure set of deterministic signals alone, one lone failing signal in the gray band, no failing signal,
// or an operator who waived a review deferral.
const (
	ReasonJudgeDefer        = "judge_defer"
	ReasonNoDimension       = "no_dimension"
	ReasonPersonFacet       = "person_facet"
	ReasonPersonReview      = "person_review"
	ReasonCorroborated      = "corroborated_failures"
	ReasonDeterministicOnly = "deterministic_only"
	ReasonSingleSignal      = "single_signal"
	ReasonAdmitted          = "admitted"
	ReasonOperatorAccept    = "operator_accept"
)

// The triggers that cost a value its standing (docs/specs/tags/definition.md §6.4, §8): mass decay below
// the recurrence floor, or an operator. A verdict-driven demotion records the admission decision's own
// reason (one of this package's Reason* constants) and a decided drop the composition reason it was
// decided under, so a stored reason always names the evidence without a second vocabulary here.
const (
	DemotionMassDecay = "mass_decay"
	DemotionOperator  = "operator"
)

// AdmissionDecision carries the disposition and the named reason that
// drove it: one of this package's Reason* constants, or an interim path's
// own reason.
type AdmissionDecision struct {
	Outcome AdmissionOutcome
	Reason  string
}

// DecideAdmission decides one candidate from its features under the pinned, versioned rule set: the
// quality version pins the judge features behind it, and the pure rule ladder runs with zero labels and
// reads nothing from the store.
//
// A judge abstention defers first. A candidate judged neither subject matter nor a dimension is the
// definition's drop leg and rejects as no_dimension; a compound the composition gate decided to keep
// reads its dimension as satisfied by that decision, so its parts-pass abstention is not a failing signal.
//
// The person class decides next: a documented individual rejects as person_facet even when the document
// is about them, the mythological, legendary, fictional, and uncertain classes defer as person_review,
// and only a tag naming no person reaches the corroborated ladder. There two or more failing signals
// reject only when at least one is judge-owned (corroborated evidence), a failure set of deterministic
// signals alone defers as deterministic_only, exactly one failing signal defers to review (the gray band
// refuses single-signal drops), and none admits.
func DecideAdmission(f AdmissionFeatures) AdmissionDecision {
	dimension := f.Dimension || f.CompositionKept
	if f.JudgeDefer {
		return AdmissionDecision{Outcome: AdmissionDefer, Reason: ReasonJudgeDefer}
	}
	if !f.SubjectMatter && !dimension {
		return AdmissionDecision{Outcome: AdmissionReject, Reason: ReasonNoDimension}
	}
	switch f.PersonClass {
	case types.PersonClassRealIndividual:
		return AdmissionDecision{Outcome: AdmissionReject, Reason: ReasonPersonFacet}
	case types.PersonClassNotPerson:
		// the only class that continues to the corroborated ladder
	default:
		return AdmissionDecision{Outcome: AdmissionDefer, Reason: ReasonPersonReview}
	}
	judgeFailures := 0
	for _, failed := range []bool{
		!f.SubjectMatter,
		!dimension,
		!f.Atomic,
		!f.NotFormGenre,
	} {
		if failed {
			judgeFailures++
		}
	}
	detFailures := 0
	for _, failed := range []bool{f.CategoryOther, f.NoAnchor} {
		if failed {
			detFailures++
		}
	}
	total := judgeFailures + detFailures
	switch {
	case total >= 2 && judgeFailures >= 1:
		return AdmissionDecision{Outcome: AdmissionReject, Reason: ReasonCorroborated}
	case detFailures >= 2:
		return AdmissionDecision{Outcome: AdmissionDefer, Reason: ReasonDeterministicOnly}
	case total == 1:
		return AdmissionDecision{Outcome: AdmissionDefer, Reason: ReasonSingleSignal}
	default:
		return AdmissionDecision{Outcome: AdmissionAdmit, Reason: ReasonAdmitted}
	}
}

// KBNotSubjectRetire reports whether a knowledge-base nomination's judge answers condemn it: the value is a
// KB nomination, the judge answered it is not a subject matter of the document, and the judge did not
// abstain. The stored defer key merges the judge's abstention with the parts-pass abstention, so a stored
// false is the judge's own answer — the unambiguous case — and an abstained answer never retires. The rule
// is one definition shared by the emission gate, the reconciliation removal and the curation removal's
// locked re-check.
func KBNotSubjectRetire(kb, subjectMatter, abstained bool) bool {
	return kb && !subjectMatter && !abstained
}

// ReasonKBNotSubject marks a knowledge-base nomination the judge answered is not a subject matter of
// the document: the injection carries no document-emission evidence to contradict that answer, so the
// single-signal gray band does not apply and the value is retired instead of held for review.
const ReasonKBNotSubject = "kb_not_subject"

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

// CompositionFeatures is one compound candidate's evidence for the split gate. The fold sets exactly one of
// PartsDimensional and PartsNotDimensional and exactly one compound status — or the deferred and unavailable
// flags — and a feature the fold cannot establish stays false, so an unrecognized combination reaches the
// switch's fail-safe branch rather than a wrong disposition.
type CompositionFeatures struct {
	PartsDimensional    bool
	PartsNotDimensional bool
	PartsDeferred       bool
	CompoundNamedUnit   bool
	CompoundComposition bool
	CompoundNoDimension bool
	CompoundDeferred    bool
	JudgeUnavailable    bool
	// Reconstructible marks that the parts reconstruct the compound: the substrate reading's firm or gray
	// band when one is sufficient, the promoted-parts proxy when none exists.
	Reconstructible bool
	// FarFromIntersection marks the substrate reading's far band: the compound selects more (or less) than
	// its parts' intersection, so it is not their product.
	FarFromIntersection bool
	SampleDisagreement  bool
}

// CompositionDecision is the pinned rule set's disposition for one compound: keep it whole, split it
// into its parts, or drop it; the named reason the composition row records; and whether the outcome
// holds the compound from automatic promotion until review.
type CompositionDecision struct {
	Disposition CompositionDisposition
	// Reason is one of this package's CompositionReason* constants; it is empty for the split disposition,
	// whose verdict source (judge, cached, conjunction) belongs to the call and is stamped by the caller
	// through the existing splitSource.
	Reason string
	// Hold reports whether the outcome withholds the compound from automatic promotion until review; it is
	// derived from Reason through compositionHolds, the single definition of the hold policy the
	// persisted-reason lookup also reads.
	Hold bool
}

// DecideComposition disposes of one compound candidate from its features under the pinned rule set of
// docs/specs/tags/definition.md §3.6/§8 and docs/specs/tags/atomicity.md §3.3–§3.5. No single signal
// decides, and evaluation order is load-bearing: a fresh-sample disagreement defers first;
// an unavailable judge keeps the compound undecided (the persisted reason holds it from promotion until a
// later verdict); an abstention defers under split_defer; then the parts test selects the branch — all
// parts dimensional means the combination branch, a failing part means the unit branch — and the compound
// reading disposes within it. In the combination branch a composition reading splits, unless a sufficient
// reconstruction reading lands far from the intersection: the whole is then not its parts' product and the
// compound holds as relational_keep for review (atomicity §3.3 step B's far leg). A no-dimension reading
// conflicts to review, and a named_unit reading keeps with its parts applied alongside; the reason recorded
// is named_unit_reconstructible, a final keep whose standing the recurrence floor and mass decay decide,
// when the reading is firm or gray (or, with no reading established, every part is a promoted store
// value), and relational_keep otherwise. A relational keep is held for review on a substrate reading;
// one resting on the promoted-parts proxy without promoted parts is store-maturity pending and unheld
// until the sweep re-disposes it. In the unit branch a named_unit reading keeps whole and a composition
// reading conflicts to review. An unrecognized combination falls to the fail-safe split_defer hold.
func DecideComposition(f CompositionFeatures) CompositionDecision {
	var decision CompositionDecision
	switch {
	case f.SampleDisagreement:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonSampleDisagreement}
	case f.JudgeUnavailable:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonJudgeUnavailable}
	case f.CompoundDeferred || f.PartsDeferred:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonSplitDefer}
	case f.PartsDimensional && f.CompoundComposition && f.FarFromIntersection:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonRelationalKeep}
	case f.PartsDimensional && f.CompoundComposition:
		decision = CompositionDecision{Disposition: CompositionSplit}
	case f.PartsDimensional && f.CompoundNoDimension:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonConflictingEvidence}
	case f.PartsDimensional && f.CompoundNamedUnit && f.Reconstructible:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonNamedUnitReconstructible}
	case f.PartsDimensional && f.CompoundNamedUnit:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonRelationalKeep}
	case f.PartsNotDimensional && f.CompoundNamedUnit:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonNamedUnit}
	case f.PartsNotDimensional && f.CompoundComposition:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonConflictingEvidence}
	case f.PartsNotDimensional && f.CompoundNoDimension:
		decision = CompositionDecision{Disposition: CompositionDrop, Reason: CompositionReasonNoDimension}
	default:
		decision = CompositionDecision{Disposition: CompositionKeep, Reason: CompositionReasonSplitDefer}
	}
	decision.Hold = compositionHolds(decision.Reason)
	return decision
}

// DecisionRuleSetVersion pins the admission, promotion, and demotion rules; the promote and demote log
// lines carry it so rule changes are traceable. Nothing stores it: every rule is pure and re-runs over
// stored criteria. The history names only what each version changed; every rule an entry does not name
// stands as its predecessor left it.
//
//   - v2 adds not_form_genre to the feature set the pinned rules read.
//   - v3–v5 ride the criteria-v3, criteria-v4 and parts-v3/quality-v5 generations with the pinned rules
//     unchanged; v5 leaves the dimension question and the language guard with the parts pass. Each bump
//     keeps the promote log's stamp rule_set=decision-%s traceable to the judging generation.
//   - v6 renames the not_person_place_work feature to not_person, the place and work components leaving
//     the rubric; the combination rules are unchanged.
//   - v7 adds the demotion rules: a decayed live mass below the recurrence floor, a decided no-dimension
//     drop, and a fresh reject or defer under the current versions revoke influence.
//   - v8 adds the retention rules: a current-version decided drop or reject standing past the retention
//     window removes the stored row.
//   - v9 structures admission: a candidate judged neither subject matter nor a dimension rejects with its
//     own no_dimension reason, and a rejection requires at least one judge-owned failing signal — a
//     failure set of deterministic signals alone defers as deterministic_only.
//   - v10 adds the operator acceptance: a review deferral waived by an editor admits the value to the
//     ordinary promotion paths.
//   - v11 releases the reconstructible named-unit composition keep from the promotion hold: the compound
//     promotes at the recurrence floor and demotes on mass decay like any provisional candidate.
//   - v12 supersedes D53's facet-veto rejection for the person question: the not_person boolean leaves
//     the feature set for the five-class person_class answer, a documented individual rejects as
//     person_facet independent of subject_matter, the non-real and undecided classes (and an absent
//     class) defer as person_review before the corroborated ladder, and only a tag naming no person
//     continues to it.
//   - v13 adds the operator-precedence rules: a sweep records fresh verdicts as evidence and notifies but
//     never revokes a promotion an operator granted (standing_source 'operator') and never re-opens an
//     acceptance; retention never removes an accepted row; an operator separation is terminal for its
//     (candidate, anchor) pair across rule-set versions.
//   - v14 adds the composition-owned dimension: a compound the composition gate decided to keep whole
//     owns the dimension question, so its parts-pass whole-phrase verdict is neither a counted signal nor
//     merged into the judge's abstention.
//   - v15 re-opens automatic promotion for floor-recovered demotions: the provisional sweep lists demoted
//     values at any age, an accepted defer promotes through the waiver, an admit verdict promotes at the
//     floor, a verdict-less row is re-judged before promoting, and operator demotions leave the automatic
//     promotion worklist.
//   - v16 removes kept-demoted rows from the automatic promotion worklist and the opening gate, so an
//     operator's keep-demoted decision outlives later verdicts; the decision ladder is unchanged.
const DecisionRuleSetVersion = "v16"

// DecidePromotion reports whether an admitted candidate at or above the configured floor promotes.
func DecidePromotion(outcome AdmissionOutcome, liveMass int64, floor int64) bool {
	return outcome == AdmissionAdmit && liveMass >= floor
}

// VerdictDemotionReasons is the closed set of triggers a verdict-driven demotion records: the admission
// decision's own reasons plus the composition reasons a decided drop demotes under. A demotion stamped with
// one of these is a rule-driven revocation — the restore action's scope — as opposed to a mass-decay or an
// operator demotion, which no rule re-derives.
var VerdictDemotionReasons = []string{
	ReasonJudgeDefer,
	ReasonNoDimension,
	ReasonPersonFacet,
	ReasonPersonReview,
	ReasonCorroborated,
	ReasonDeterministicOnly,
	ReasonSingleSignal,
	CompositionReasonPartRejected,
}

// Standing provenance recorded on a promoted tag row. Operator standing is a human decision and outlives
// criteria-version re-judgments: a sweep records the fresh verdict as evidence and notifies, never demotes.
// Automatic standing answers to the ordinary demotion rules, mass decay included.
const (
	StandingAuto     = "auto"
	StandingOperator = "operator"
)

// Promotion reasons recorded in the audit log. Producers and the provenance mapping share these names, so
// a new promotion path cannot silently fall back to automatic standing by inventing a spelling.
const (
	PromoteReasonHumanApprove    = "human-approve"
	PromoteReasonSweep           = "sweep"
	PromoteReasonSweepAccepted   = "sweep-accepted"
	PromoteReasonSweepRepromote  = "sweep-repromote"
	PromoteReasonRejudge         = "rejudge"
	PromoteReasonRejudgeAccepted = "rejudge-accepted"
)

// StandingSourceForPromoteReason maps a promotion's audit reason to the provenance the row records. Human
// approval and the acceptance-governed paths are operator decisions; every automatic path stays auto and
// answers to the ordinary demotion rules.
func StandingSourceForPromoteReason(reason string) string {
	switch reason {
	case PromoteReasonHumanApprove, PromoteReasonSweepAccepted, PromoteReasonRejudgeAccepted:
		return StandingOperator
	default:
		return StandingAuto
	}
}

// WithAcceptance resolves one derived decision against an operator acceptance: while an acceptance is
// stamped on a provisional value, any defer — cached or freshly judged — admits it to the ordinary promotion
// floor, so a criteria-version bump or a re-judge never re-opens the deferral the operator waived. A
// rejection is never waived (the operator rejects to remove the value), and a missing acceptance still
// keeps the derived decision. The acceptance is consumed by promotion and revoked only by an operator
// action, never by a newer verdict.
func WithAcceptance(derived AdmissionDecision, acceptedAt time.Time) AdmissionDecision {
	if acceptedAt.IsZero() || derived.Outcome != AdmissionDefer {
		return derived
	}
	return AdmissionDecision{Outcome: AdmissionAdmit, Reason: ReasonOperatorAccept}
}

// DecideMassDemotion reports whether live mass below the configured recurrence floor drops standing.
func DecideMassDemotion(liveMass int64, floor int64) bool {
	return liveMass < floor
}

// RetentionFeatures is the evidence the retention rule reads for one stored row: whether the current
// criteria version has decided it names no dimension or failed admission, whether review holds it, whether
// the orphan sweep owns it because its live extension is empty, and whether the decision has stood past
// the retention window. The decision features default false, so absence of a decision never removes;
// IdentityHeld is the caller's hold read and must be established before the rule runs.
type RetentionFeatures struct {
	DecidedDrop   bool
	RejectStamped bool
	IdentityHeld  bool
	LiveMassZero  bool
	DecisionOld   bool
}

// DecideRetention reports whether a stored row may be removed: only a current-version decided drop or
// admission reject whose decision has stood past the retention window, with no identity hold and live mass
// above zero. A row with an empty live extension belongs to the orphan sweep, and a held or undecided row
// stays for review — absence of evidence never removes (docs/specs/tags/definition.md §6.4).
func DecideRetention(f RetentionFeatures) bool {
	return (f.DecidedDrop || f.RejectStamped) && !f.IdentityHeld && !f.LiveMassZero && f.DecisionOld
}

// PolicyVersion is bumped whenever the policy's gates, guards, thresholds, or band semantics change. v2
// re-judges the cached pair verdicts: the judge's answer became a typed relation with an explicit canonical
// direction, so a verdict stamped under v1 is never reused. The staged design is fully specified in
// docs/specs/tags/definition.md §6.5.
const PolicyVersion = "v2"

// PolicyAction is what the policy says about a candidate tag's name.
type PolicyAction int

// The actions a policy decision can take: pass the query through unchanged (no usable evidence), mark an
// exact identity match, or keep the query beside an ambiguous-band neighbour.
const (
	PolicyActionPassthrough PolicyAction = iota
	PolicyActionReplace
	PolicyActionKeep
)

// PolicyReason names why a policy decision took its action, the audit trail of the pinned rules.
type PolicyReason string

// The reasons a policy decision can carry: an exact identity on the top candidate, the ambiguous band
// between candidates, no candidates at all, or the ranked slice being shorter than the query list.
const (
	PolicyReasonIdentity     PolicyReason = "identity"
	PolicyReasonBand         PolicyReason = "ambiguous_band"
	PolicyReasonNoCandidates PolicyReason = "no_candidates"
	PolicyReasonShortSlice   PolicyReason = "short_slice"
)

// PolicyDecision is the pinned matcher-policy outcome for one query: the query, the output name seeded with
// the query and overwritten by the identity plan, the candidate it judged and the similarity that informed
// it, and the action and reason.
type PolicyDecision struct {
	Query  string
	Output string
	Target string
	Sim    float64
	Action PolicyAction
	Reason PolicyReason
}

// EvaluatePolicy decides each query against the ranked result at the matching position; queries beyond the
// ranked slice pass through unchanged.
func EvaluatePolicy(queries []string, ranked []matcher.RankResult) []PolicyDecision {
	decisions := make([]PolicyDecision, len(queries))
	for i, query := range queries {
		decisions[i] = evaluate(query, ranked, i)
	}
	return decisions
}

func evaluate(query string, ranked []matcher.RankResult, i int) PolicyDecision {
	d := PolicyDecision{Query: query, Output: query, Action: PolicyActionPassthrough, Reason: PolicyReasonShortSlice}
	if i >= len(ranked) {
		return d
	}

	if len(ranked[i].Candidates) == 0 {
		d.Reason = PolicyReasonNoCandidates
		return d
	}

	cand := ranked[i].Candidates[0]
	d.Target = cand.Tag
	d.Sim = cand.Similarity

	if cand.Tag == query {
		d.Action = PolicyActionReplace
		d.Reason = PolicyReasonIdentity
		return d
	}

	d.Action = PolicyActionKeep
	d.Reason = PolicyReasonBand
	return d
}
