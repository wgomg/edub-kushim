package tags

import (
	"encoding/json"
	"slices"
)

// IdentityRuleSetVersion pins the birth-time identity rules and the judging body's criteria text; bump
// it when either changes. v1 added the plural rule to the fold-gate criteria; v2 added the derivational
// adjective proposal to the mechanical proposal body; v3 adds the morphographic proposal to the same
// body and the store-anchored rejection routing to the birth rules, the criteria text unchanged; v4
// rewords the pair judge's doubt clause so morphographic and derivation pairs can answer same, the mechanical
// rules unchanged; v5 hardens the split-seam fold — suffix-local morphological anchors over the promoted
// store view — while the birth-time rules and the judging body's criteria are unchanged; v6 adds the
// deterministic variant-class bypass at the unresolved pair loops — the pinned orthographic spelling
// table and literal token permutation resolve mechanically — while the judging body's criteria and the
// house-form map are unchanged; v7 replaces the split seam's shape-based legs (the pinned derivational
// transforms and the suffix-local morphographic distance) with the generated attested pertainym table
// (identityfolds.go) — the seam folds only attested derivations, while the judged identity path still
// proposes shapes and the fold gate confirms them; v8 refines the split seam (a part with more than one
// attested base folds only when exactly one base is a live store value, and a part that did not fold
// through the attestation table may fold onto a pinned deterministic variant anchor) and adds the
// house-form/language step to the birth-time canonical direction before the M4 tie-break. The store reset
// truncates tag_identity_event, so no cached identity verdict survives to invalidate. v9 replaces the seam's
// exactly-one-live-base rule with the primary-sense rule (a multi-base part folds only onto its primary base,
// the residue routed to the phrase-context judged path) and consults the pinned variant classes at birth, so
// a store-anchored orthographic or permutation twin resolves mechanically without a judge. v10 drops the
// similarity context from the pair-adjudication prompt — the two terms are the gate's only evidence — so
// the judged criteria are pinned under the new stamp. v11 embeds the shared tag definition in the identity
// and pair-adjudication prompts. v12 adds the informational fold_class question after the three booleans: the
// judging body labels the term's fold-relation class; the three boolean answers remain the decision gate, and
// the held kinds are unchanged. v13 replaces the pair-adjudication answer with the typed relation — the
// judged answer is same_concept, near_synonym, distinct, or uncertain — plus an explicit canonical direction;
// only a same_concept answer whose direction names a winner folds, and the mechanical rules and the
// single-name judge's criteria are unchanged. v14 adds the exact tokenization class to the pinned variant
// classes — ordered tokens concatenating to one string — and extends the birth-time variant signatures and
// the split-seam variant anchor to it, with the spaced form canonical; the judging body's criteria are
// unchanged. The relation gate that now precedes fold evidence carries its own stamp (RelationRuleSetVersion)
// because it is an additive precondition: gating a proposal must not retire the fold verdicts recorded under
// this version. Guards read identity holds stamp-agnostically, so a bump re-judges and re-stamps evidence but
// never releases an existing hold; only the re-judge path reads the current stamp.
const IdentityRuleSetVersion = "v14"

// RelationRuleSetVersion pins the relation gate's prompt and criteria text, the judged precondition a fold
// proposal passes before any fold evidence exists. It is a separate stamp because the gate is additive: an
// unrelated verdict drops a proposal without invalidating the fold verdicts already recorded under the
// identity rule set, so a gate change never releases the holds those verdicts withhold.
const RelationRuleSetVersion = "v1"

// The IdentityKind* values name the evidence rows the identity machinery records: base-form proposals,
// the fold gate, the conventional-form check, same-intent shape flags, and the relation gate that decides
// whether a fold proposal reaches the fold judge at all.
const (
	IdentityKindBaseForm         = "base_form"
	IdentityKindFoldGate         = "fold_gate"
	IdentityKindConventionalForm = "conventional_form"
	IdentityKindSameIntent       = "same_intent"
	IdentityKindRelationGate     = "relation_gate"
)

// The verdict values an identity evidence row carries. Separate is the operator's separation verdict
// over a refused fold: it refuses the fold for every later read but never counts as a hold.
const (
	IdentityVerdictFold      = "fold"
	IdentityVerdictStand     = "stand"
	IdentityVerdictConfirmed = "confirmed"
	IdentityVerdictRejected  = "rejected"
	IdentityVerdictStands    = "stands"
	IdentityVerdictDefer     = "defer"
	IdentityVerdictSeparate  = "separate"
	IdentityVerdictRelated   = "related"
	IdentityVerdictUnrelated = "unrelated"
)

// allIdentityHoldKinds is the single definition of which evidence kinds can withhold a tag: the hold
// read filters on exactly these kinds and the operator's separation journals a clearing row for each,
// so extending the set cannot leave the two out of step.
var allIdentityHoldKinds = []string{IdentityKindBaseForm, IdentityKindFoldGate}

// IdentityHoldKinds returns every identity evidence kind whose refused verdict can withhold a tag from
// promotion, cloned.
func IdentityHoldKinds() []string { return slices.Clone(allIdentityHoldKinds) }

// Disposition is what the deterministic plan says to do with one
// candidate name.
type Disposition string

// The dispositions a registration can carry: resolve to an existing
// canonical, register a new tag (provisional when flagged), conflict on a
// house-form key match, alias onto a resolved canonical, defer to the
// judging body, or reject as invalid.
const (
	DispositionApply    Disposition = "apply"
	DispositionRegister Disposition = "register"
	DispositionConflict Disposition = "conflict"
	DispositionAlias    Disposition = "alias"
	DispositionDefer    Disposition = "defer"
	DispositionInvalid  Disposition = "invalid"
)

// AliasAction records one alias to write: the alias name, its canonical
// target, and whether the alias's own tag row should leave the store once
// the alias exists.
type AliasAction struct {
	AliasName         string
	Canonical         string
	RemoveExistingTag bool
}

// AliasOutcome is what one planned alias action did: whether it applied at all and how many documents
// it re-pointed; a skipped action — a blocked name, an existing alias, or a missing row — reports Applied
// false with zero documents.
type AliasOutcome struct {
	Applied    bool
	Reassigned int64
}

// Registration is the plan's outcome for one candidate name: the raw input, its normalized and house-formed
// form, the disposition, and whether it registers provisionally. Fold proposals ride in the plan's own
// relation-gate evidence, not on the registration.
type Registration struct {
	Input       string
	Name        string
	Resolved    string
	Disposition Disposition
	Provisional bool
	Origin      string
}

// The tag origins recorded on the tag row at birth: the enrichment analyzer, a split part, an operator
// create, or a knowledge-base term — a containment nomination or a part a kb-nominated compound applied.
const (
	TagOriginAnalyzer = "analyzer"
	TagOriginSplit    = "split"
	TagOriginOperator = "operator"
	TagOriginKB       = "kb"
)

// EvidenceRow is one pending identity judgment: its kind, the candidate and partner names, the criteria the
// judging body receives (JSON), the verdict once judged, the model that judged, and the rule-set stamp the
// row carries. An empty RuleSetVersion takes IdentityRuleSetVersion; the relation gate stamps its rows
// under RelationRuleSetVersion.
type EvidenceRow struct {
	Kind           string
	Candidate      string
	Partner        string
	Criteria       json.RawMessage
	Verdict        string
	Model          string
	RuleSetVersion string
}

// CompositionDisposition is what the composition machinery decides to do with one compound: split it
// into its parts, keep it whole as a dimension, or drop it. It is the composition counterpart of the
// AdmissionOutcome, so the pinned rule set and the persisted rows share a unified typed vocabulary.
type CompositionDisposition string

// The three composition dispositions. The zero value matches none of them, so an unset disposition is
// never silently read as keep or drop.
const (
	CompositionSplit CompositionDisposition = "split"
	CompositionKeep  CompositionDisposition = "keep"
	CompositionDrop  CompositionDisposition = "drop"
)

// The reasons a composition row carries: its verdict source — a fresh judge call, a cached verdict, the
// conjunction grammar fallback, or components that failed validation — the absence of any judge verdict
// (judge_unavailable), the degrade reason when a split's part could not survive admission (part_rejected,
// written by the enricher), and the pinned decision reasons — a named-unit keep, its reconstructible gray
// class, the combination-branch relational keep, a no-dimension drop, a deferred split, parts-versus-compound
// disagreement, and cross-sample disagreement.
const (
	CompositionReasonJudge                    = "judge"
	CompositionReasonCached                   = "cached"
	CompositionReasonConjunction              = "conjunction"
	CompositionReasonInvalidComponents        = "invalid_components"
	CompositionReasonJudgeUnavailable         = "judge_unavailable"
	CompositionReasonPartRejected             = "part_rejected"
	CompositionReasonNamedUnit                = "named_unit"
	CompositionReasonNamedUnitReconstructible = "named_unit_reconstructible"
	CompositionReasonRelationalKeep           = "relational_keep"
	CompositionReasonNoDimension              = "no_dimension"
	CompositionReasonSplitDefer               = "split_defer"
	CompositionReasonConflictingEvidence      = "conflicting_evidence"
	CompositionReasonSampleDisagreement       = "sample_disagreement"
	CompositionReasonPartialParts             = "partial_parts"
	CompositionReasonOperator                 = "operator"
	CompositionReasonOperatorKeep             = "operator_keep"
	CompositionReasonConflictArbitrated       = "conflict_arbitrated"
)

// compositionHoldReasons is the single definition of which composition reasons withhold a compound from
// promotion until review or a criteria-version bump (docs/specs/tags/atomicity.md §3.5): the cross-sample,
// conflict, and deferred outcomes, the relational named-unit keep, a degraded keep no judge answered, and
// a decided drop, which mass must not resurrect.
var compositionHoldReasons = []string{
	CompositionReasonSplitDefer,
	CompositionReasonConflictingEvidence,
	CompositionReasonSampleDisagreement,
	CompositionReasonRelationalKeep,
	CompositionReasonJudgeUnavailable,
	CompositionReasonNoDimension,
	CompositionReasonPartRejected,
}

// CompositionHoldReasons returns every composition reason that withholds a compound from promotion.
// It is the list query filters pass to SQL so a state predicate cannot drift from compositionHolds.
func CompositionHoldReasons() []string {
	return slices.Clone(compositionHoldReasons)
}

// compositionHolds reports whether reason withholds a compound from promotion.
func compositionHolds(reason string) bool {
	return slices.Contains(compositionHoldReasons, reason)
}

// decidedCompositionKeepReasons is the single definition of the keeps that decide the composition gate's
// question: the named-unit keep, its reconstructible gray class, and the relational keep on a substrate
// reading. A keep under any of these leaves the dimension question answered, so the parts pass neither
// owns it nor stamps a verdict over it.
var decidedCompositionKeepReasons = []string{
	CompositionReasonNamedUnit,
	CompositionReasonNamedUnitReconstructible,
	CompositionReasonRelationalKeep,
}

// DecidedCompositionKeep reports whether a composition disposition and reason leave the composition gate
// owning the dimension question: a keep under one of the decided-keep reasons. Every other reason — a
// deferred split, a conflict, a degraded keep, an operator decision, a drop or a split — leaves the
// quality gate's own signals in charge.
func DecidedCompositionKeep(disposition CompositionDisposition, reason string) bool {
	return disposition == CompositionKeep && slices.Contains(decidedCompositionKeepReasons, reason)
}

// CompositionAction names the operator actions one recorded composition decision calls for, derived
// from the same hold policy compositionHolds applies: Undecided offers a split or a keep, Keep offers
// the parts-alongside application or a keep, Degraded offers a re-judge, and Drop offers nothing but
// a retire. An empty action means the decision is already final and needs no operator input.
type CompositionAction string

// The composition action classes, in the order the review queue offers them.
const (
	CompositionActionUndecided CompositionAction = "undecided"
	CompositionActionKeep      CompositionAction = "keep"
	CompositionActionDegraded  CompositionAction = "degraded"
	CompositionActionDrop      CompositionAction = "drop"
)

// CompositionActionFor classifies one journal row for the review queue: a decided drop can only be retired,
// a degraded keep must be judged again, the relational named-unit keep applies its parts alongside when its
// reading is the substrate's, and the remaining holds split or keep. A final keep reports the empty action,
// and so does a relational keep resting on the promoted-parts proxy — store maturity, not review, is what
// it waits on, so the queue offers no composition action for it.
func CompositionActionFor(disposition CompositionDisposition, reason, readingSource string) CompositionAction {
	if disposition == CompositionDrop {
		return CompositionActionDrop
	}
	if reason == CompositionReasonJudgeUnavailable {
		return CompositionActionDegraded
	}
	if !compositionHolds(reason) {
		return ""
	}
	if reason == CompositionReasonRelationalKeep {
		if ProxyRelationalKeep(reason, readingSource) {
			return ""
		}
		return CompositionActionKeep
	}
	return CompositionActionUndecided
}

// CompositionRow is one decomposition verdict over a judged compound. Parts means by disposition: a split's
// validated components, a keep's applied-alongside parts, empty otherwise. Reconstructible is the signal the
// parts test read — the substrate reading's firm or gray band when sufficient, the promoted-parts proxy
// otherwise — and is nil when no parts verdict exists; Reading keeps the evidence behind it, so a held or
// diverted compound is auditable from its row alone. Model names the row's producer: the judging model, the
// stored verdict's model on a cached verdict, the deterministic marker for a mechanical row, or operator for
// an operator row — only the judge_unavailable keep carries none, as an undecided pending class.
type CompositionRow struct {
	DocumentID      int64
	Candidate       string
	Parts           []string
	Disposition     CompositionDisposition
	Reason          string
	CriteriaVersion string
	Model           string
	Reconstructible *bool
	Reading         *CompositionReading
}

// ProxyRelationalKeep reports whether this row is a relational keep resting only on the promoted-parts
// proxy. A row without evidence is not a proxy keep, so the hold it would otherwise carry stands and
// malformed evidence never releases a compound.
func (r CompositionRow) ProxyRelationalKeep() bool {
	if r.Reading == nil {
		return false
	}
	return ProxyRelationalKeep(r.Reason, r.Reading.Source)
}

// CompositionReading is the reconstructibility evidence behind one composition row: the substrate's numbers
// when a sufficient reading decided the parts test, or just which fallback answered, so the decision stays
// auditable without the measurement run that would re-derive it.
type CompositionReading struct {
	Source            string  `json:"source"`
	Band              string  `json:"band,omitempty"`
	State             string  `json:"state,omitempty"`
	Mass              int64   `json:"mass,omitempty"`
	PartsIntersection int64   `json:"parts_intersection,omitempty"`
	Both              int64   `json:"both,omitempty"`
	Excess            int64   `json:"excess,omitempty"`
	Deficit           int64   `json:"deficit,omitempty"`
	ExcessRatio       float64 `json:"excess_ratio,omitempty"`
	DeficitRatio      float64 `json:"deficit_ratio,omitempty"`
}

// Source names what answered a composition row's parts test — the substrate reading, the promoted-parts
// proxy, or nothing — so an audited row distinguishes a real reading from a fallback.
const (
	ReconstructibilitySourceSubstrate = "substrate"
	ReconstructibilitySourceProxy     = "proxy"
	ReconstructibilitySourceAbsent    = "absent"
)

// ReadingSource names what answered a composition row's parts test, as recorded in the row's reading
// evidence. It returns the empty string when the evidence is absent or unreadable, so malformed evidence
// never reads as a source.
func ReadingSource(reading json.RawMessage) string {
	var recorded struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(reading, &recorded); err != nil {
		return ""
	}
	return recorded.Source
}

// Plan is the deterministic identity plan for a batch of candidate
// names: registrations, alias writes, the evidence rows the judging
// body must settle before anything is written, and the decomposition
// verdicts the split gate recorded for its judged compounds (the
// enricher stamps each row's document id and attaches them; the
// planners leave them empty).
type Plan struct {
	Registrations      []Registration
	Aliases            []AliasAction
	Evidence           []EvidenceRow
	Composition        []CompositionRow
	SkipBlocklistCheck bool
}

// RemovedStoreNames lists the names whose own tag rows leave the store
// because their alias actions say so.
func (p Plan) RemovedStoreNames() []string {
	var out []string
	for _, action := range p.Aliases {
		if action.RemoveExistingTag {
			out = append(out, action.AliasName)
		}
	}
	return out
}

// DropTagNames returns the plan without the registrations and pending
// evidence rows of the given names, so a candidate the admission decision
// rejected is never written; a registration matches by its output name or
// by its raw input, since a deterministic plan's output is house-formed
// and the caller holds emission names. Evidence naming a rejected partner
// goes too, or a later fold could rename a kept candidate onto it.
func (p Plan) DropTagNames(rejected map[string]bool) Plan {
	if len(rejected) == 0 {
		return p
	}
	registrations := make([]Registration, 0, len(p.Registrations))
	for _, reg := range p.Registrations {
		if rejected[reg.Name] || rejected[reg.Input] {
			continue
		}
		registrations = append(registrations, reg)
	}
	evidence := make([]EvidenceRow, 0, len(p.Evidence))
	for _, row := range p.Evidence {
		if rejected[row.Candidate] || rejected[row.Partner] {
			continue
		}
		evidence = append(evidence, row)
	}
	p.Registrations = registrations
	p.Evidence = evidence
	return p
}

// StoreView is the store state a plan is computed against: the live
// names, the aliases that resolve them, and the blocklist.
type StoreView struct {
	Names   []string
	Aliases map[string]string
	Blocked map[string]struct{}
}

// PlanDeterministic plans the disposition of candidate names against the
// store view. It never proposes a fold, adjudicates, or writes an alias:
// flagged shape relations register provisionally and leave pending
// evidence rows for the judging body.
func PlanDeterministic(names []string, view StoreView) Plan {
	byKey := StoreNames(view.Names)

	ix := NewNameIndex(view.Names)
	plan := Plan{}
	for _, raw := range names {
		name := StoredName(raw)
		reg := Registration{Input: raw, Name: name, Disposition: DispositionRegister}
		if name == "" {
			reg.Disposition = DispositionInvalid
			plan.Registrations = append(plan.Registrations, reg)
			continue
		}
		if _, blocked := view.Blocked[name]; blocked {
			reg.Disposition = DispositionInvalid
			plan.Registrations = append(plan.Registrations, reg)
			continue
		}
		if canonical, ok := view.Aliases[name]; ok {
			reg.Disposition = DispositionApply
			reg.Resolved = canonical
			plan.Registrations = append(plan.Registrations, reg)
			continue
		}
		if existing, ok := byKey[Key(name)]; ok {
			if existing == name {
				reg.Disposition = DispositionConflict
			} else {
				reg.Disposition = DispositionApply
			}
			reg.Resolved = existing
			plan.Registrations = append(plan.Registrations, reg)
			continue
		}
		flagged := false
		for _, existing := range view.Names {
			if !ix.ShapeRelated(name, existing) {
				continue
			}
			flagged = true
			plan.Evidence = append(plan.Evidence, EvidenceRow{
				Kind:      IdentityKindSameIntent,
				Candidate: name,
				Partner:   existing,
			})
		}
		fold, source := FoldProposal(name, byKey)
		if fold != "" {
			flagged = true
			plan.Evidence = append(plan.Evidence, EvidenceRow{
				Kind:           IdentityKindRelationGate,
				Candidate:      name,
				Criteria:       RelationGateCriteriaRecord(fold, source, nil),
				RuleSetVersion: RelationRuleSetVersion,
			})
		}
		if flagged {
			reg.Provisional = true
		}
		plan.Registrations = append(plan.Registrations, reg)
	}
	return plan
}
