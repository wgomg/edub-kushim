// Package admission is the tag admission machinery the enricher delegates to: decomposition decisions
// on compound tags, pinned-policy verdicts on pair matches, quality judging of novel tags, and identity
// resolution of candidate names against the store. It returns decisions to the caller; its own writes
// are the verdict and quality event rows it journals, plus the identity resolver's alias applications
// through curation. The rules it enforces are pinned in tags/policy; the flows are documented in
// docs/developer-guide/consolidation.md.
//
// It also hosts the completeness coverage audit (AuditRunner and its task handler), a standalone
// verification pass rather than an admission decision. It lives here because it reads the emission
// gate's fan resolution and shares the judged-call machinery and event journaling, but it runs to
// completion instead of returning a decision, and it writes coverage events, the sweep register, and
// document-tag fills directly. Its contract is specified in docs/specs/tags/completeness.md.
package admission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/kb"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/policy"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

const (
	// the pinned no-anchor similarity cut, carried over from the
	// pre-definition quality gate and deliberately not operator-tunable
	tagQualityNoAnchorSimilarity = 0.60

	// qualityBatchSize bounds one quality-judge call's candidate list
	qualityBatchSize = 40

	// reasons the interim paths record: no judge answered the candidate, or
	// the cached row predates the dimension rubric
	reasonJudgeUnavailable = "judge_unavailable"
	reasonLegacyPass       = "legacy_pass"
	reasonLegacyReject     = "legacy_reject"

	// reasonLanguageReview marks a non-English value the language guard could not translate: it is held
	// for review instead of being admitted plain
	reasonLanguageReview = "language_review"

	// ReasonKBNotSubject marks a knowledge-base nomination the judge answered is not a subject matter of
	// the document: the injection carries no document-emission evidence to contradict that answer, so the
	// single-signal gray band does not apply and the value is retired instead of held for review
	ReasonKBNotSubject = "kb_not_subject"
)

// Adjudicator is the document-level admission machinery: it decomposes compound tags, journals pair
// verdicts, and judges the quality of novel tags. The enricher holds one and delegates the corresponding
// flow steps.
type Adjudicator struct {
	config  *config.Config
	logger  *log.Logger
	queries *database.Queries
	runner  *tools.Runner
	kb      *kb.Store
}

// NewAdjudicator wires the machinery. When the LLM adjudicator or the quality judge is not configured,
// the corresponding steps degrade: conjunction splits fall back to the plain grammar split and novel
// tags stay, born provisional. A nil knowledge base store disables the KB nomination and containment
// channels without touching any other step.
func NewAdjudicator(cfg *config.Config, logger *log.Logger, queries *database.Queries, runner *tools.Runner, store *kb.Store) *Adjudicator {
	return &Adjudicator{
		config:  cfg,
		logger:  logger,
		queries: queries,
		runner:  runner,
		kb:      store,
	}
}

// PartVerdict is one resolved part value's verdict from the persisted cache or a fresh judge call: the
// dimensional answer, whether the judge abstained, and whether a concurrent writer's stored row disagreed
// with this sample. Exported as the vocabulary of the verdict store's parts reader.
type PartVerdict struct {
	Dimensional  bool
	Deferred     bool
	Disagreement bool
}

// CompoundVerdict is one compound candidate's verdict from the persisted cache or a fresh judge call: the
// status, whether the judge abstained, the model behind a fresh call, whether it came from the cache, and
// whether a concurrent writer's stored row disagreed with this sample. Exported as the vocabulary of the
// verdict store's compounds reader.
type CompoundVerdict struct {
	Status       analyzer.TagCompoundStatus
	Deferred     bool
	Model        string
	Cached       bool
	Disagreement bool
}

// DecomposeTags runs the split gate over the compound candidates.
//
// The returned tag list is the input with approved decompositions expanded in place, dropped compounds
// removed, and kept compounds' alongside parts inserted after them, plus one composition evidence row per
// judged candidate. The fourth return is the final alongside map, keyed by emitting compound name, so the
// caller can attribute every part the list carries — including store-existing keeps that produce no
// composition row.
//
// A compound whose key is already stored is an application, not a candidate, only when a persisted verdict
// under the current criteria version decides it; an undecided or degraded candidate is re-judged when an
// adjudicator is configured and skipped otherwise. An operator split rule replaces the name with its
// recorded parts before classification and writes no composition row, with alias canonicalization left to
// the identity plan; the same substitution applies to every name the gate derives afterwards — judged split
// components, alongside parts and the composition rows' parts, which record the final applied names.
// Without an adjudicator the conjunction fallback splits explicit coordination and keeps the rest under
// judge_unavailable.
//
// storeKeys is the store's names plus alias keys; promotedNames the promoted Key→name view the fold
// resolution and reconstructibility signal read; docId the emitting document stamped on fresh verdict rows
// (0 stores NULL provenance). A non-nil error is returned only when the provider account cannot pay or a
// lookup fails; every other failure degrades to keeping the compounds.
func (a *Adjudicator) DecomposeTags(ctx context.Context, names []string, storeKeys map[string]struct{}, promotedNames map[string]string, filter *analyzer.TagFilter, docId int64, reqID string) ([]string, []tags.CompositionRow, map[string][]string, error) {
	// a recorded operator split is an application, not a judgment: it replaces the name before classification
	// and reaches neither the store-existing skip nor the judges; the application writes no composition row
	// the expansion runs to a fixpoint so a rule whose parts are themselves ruled resolves fully
	expander := a.newRuleExpansion()
	if len(names) > 0 {
		expanded, err := expander.expand(ctx, names, reqID)
		if err != nil {
			return nil, nil, nil, err
		}
		names = expanded
	}

	var candidates []string
	seenCandidates := make(map[string]bool, len(names))
	var storeExisting []string
	seenStore := make(map[string]bool, len(names))
	for _, name := range names {
		if tags.ClassifyShape(name) != tags.ShapeCompound {
			continue
		}
		if _, stored := storeKeys[tags.Key(name)]; stored {
			if !seenStore[name] {
				seenStore[name] = true
				storeExisting = append(storeExisting, name)
			}
			continue
		}
		if seenCandidates[name] {
			continue
		}
		seenCandidates[name] = true
		candidates = append(candidates, name)
	}

	var skipped []string
	if len(storeExisting) > 0 {
		states, err := tags.CompositionStatesForNames(ctx, a.queries, storeExisting, analyzer.TagSplitVersion)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, name := range storeExisting {
			state, ok := states[tags.StoredName(name)]
			switch {
			case ok && state.Decided:
				a.logger.Debug(reqID, "tag split[%s]: skip %q (reason=store_existing disposition=%s)",
					analyzer.TagSplitVersion, name, state.Disposition)
				if state.Disposition == tags.CompositionKeep {
					skipped = append(skipped, name)
				}
			case tags.IsPeriodClass(tags.HouseForm(name)):
				// a seeded period is a store value decided by fiat: applied whole, never re-judged, and with
				// no parts alongside — its ordinal and unit are not dimensions
				a.logger.Debug(reqID, "tag split[%s]: skip %q (reason=store_existing period)", analyzer.TagSplitVersion, name)
			case !a.runner.HasTagAdjudicator():
				a.logger.Debug(reqID, "tag split[%s]: skip %q (reason=store_existing undecided, no adjudicator)",
					analyzer.TagSplitVersion, name)
			default:
				a.logger.Debug(reqID, "tag split[%s]: store-existing %q re-judged (reason=undecided)", analyzer.TagSplitVersion, name)
				seenCandidates[name] = true
				candidates = append(candidates, name)
			}
		}
	}

	if len(candidates) == 0 && len(skipped) == 0 {
		return names, nil, nil, nil
	}

	alongsideByCompound := a.storedCoverage(ctx, skipped, promotedNames, storeKeys, filter, reqID)

	if !a.runner.HasTagAdjudicator() {
		expanded, rows, err := a.conjunctionSplits(names, candidates, promotedNames, storeKeys, filter, reqID)
		if err != nil {
			return nil, nil, nil, err
		}
		expanded, err = expander.expandDerived(ctx, expanded, alongsideByCompound, rows, reqID)
		if err != nil {
			return nil, nil, nil, err
		}
		return withAlongside(expanded, alongsideByCompound), rows, alongsideByCompound, nil
	}

	rows, err := a.JudgeCompounds(ctx, candidates, storeKeys, promotedNames, filter, docId, reqID)
	if err != nil {
		return nil, nil, nil, err
	}
	components := make(map[string][]string, len(candidates))
	dropped := make(map[string]bool, len(candidates))
	for _, row := range rows {
		switch row.Disposition {
		case tags.CompositionSplit:
			components[row.Candidate] = row.Parts
		case tags.CompositionDrop:
			dropped[row.Candidate] = true
		default:
			if len(row.Parts) > 0 {
				alongsideByCompound[row.Candidate] = row.Parts
			}
		}
	}
	expanded, err := expander.expandDerived(ctx, expandCandidates(names, components, dropped), alongsideByCompound, rows, reqID)
	if err != nil {
		return nil, nil, nil, err
	}
	return withAlongside(expanded, alongsideByCompound), rows, alongsideByCompound, nil
}

// JudgeCompounds is the compound judgment the emission gate's DecomposeTags and the stored-compound sweep
// share, so a candidate disposes identically on either path. It returns one criterion-versioned row per
// candidate, in order: a split row's parts are its components, a keep row's are the parts applied alongside.
// The rows carry no document — docId stamps only the fresh verdict rows the judgment writes (0 is the
// sweep's document-less provenance) — and the emission path stamps each returned row's own document. The
// parts test reads the substrate's reconstructibility over each judged cover; a compound the store does not
// hold has no extension, so the prospective ladder's promoted-parts proxy answers for it.
func (a *Adjudicator) JudgeCompounds(ctx context.Context, candidates []string, liveNames map[string]struct{}, promotedNames map[string]string, filter *analyzer.TagFilter, docId int64, reqID string) ([]tags.CompositionRow, error) {
	store := NewVerdictStore(a.queries, a.runner, a.logger, VerdictModels{Gate: a.config.ResolvedLexicalGateLlm().Model, Fold: a.config.ResolvedAdjudicatorLlm().Model}, tags.PromotedKeys(promotedNames))
	substrate := tags.NewStore(a.queries)
	fans := make(map[string]Fan, len(candidates))
	for _, candidate := range candidates {
		fan, ferr := a.resolveFan(ctx, store, candidate, promotedNames, liveNames, docId, reqID)
		if ferr != nil {
			return nil, ferr
		}
		fans[candidate] = fan
	}

	seenValues := make(map[string]bool)
	var values []string
	for _, candidate := range candidates {
		for _, seg := range tags.DeriveSegments(candidate) {
			resolved := fans[candidate].Resolved[seg]
			if resolved == "" || seenValues[resolved] {
				continue
			}
			seenValues[resolved] = true
			values = append(values, resolved)
		}
	}

	partVerdicts, err := store.Parts(ctx, values, docId, reqID)
	if err != nil {
		return nil, err
	}
	// a segment the store already holds is a value by definition, so it reads dimensional and its cover span
	// needs no parts verdict; a phrase-fold abstention is not seeded here — it is scoped to the fan that
	// produced it, so it never holds an unrelated compound through the shared verdict map
	orderedFans := make([]Fan, 0, len(candidates))
	for _, candidate := range candidates {
		orderedFans = append(orderedFans, fans[candidate])
	}
	seedStoreValues(partVerdicts, orderedFans, liveNames)
	compoundVerdicts, err := store.Compounds(ctx, candidates, docId, reqID)
	if err != nil {
		return nil, err
	}

	// resolve every judged cover once and read the substrate's reconstructibility in one batched pass, so the
	// judgment issues three queries per batch rather than a handful per candidate
	covers := make([][]string, len(candidates))
	coverComplete := make([]bool, len(candidates))
	compounds := make([]string, 0, len(candidates))
	coverPartsList := make([][]string, 0, len(candidates))
	for i, candidate := range candidates {
		// the coarsest cover's segments when the fan has a full multi-segment cover, otherwise the flat
		// resolved content the unit branch's deferred/unavailable reads consume
		covers[i], coverComplete[i] = coverParts(fans[candidate], liveNames, partVerdicts)
		if coverComplete[i] && len(covers[i]) > 0 {
			compounds = append(compounds, candidate)
			coverPartsList = append(coverPartsList, covers[i])
		}
	}
	readings, rerr := substrate.ReconstructibilityBatch(ctx, compounds, coverPartsList)
	if rerr != nil {
		// evidence that cannot be read is not evidence: the proxy answers rather than the batch failing
		a.logger.Warn(reqID, "tag split[%s]: reconstructibility batch failed: %v", analyzer.TagSplitVersion, rerr)
		readings = nil
	}

	rows := make([]tags.CompositionRow, 0, len(candidates))
	type judgedCandidate struct {
		cv              CompoundVerdict
		fan             Fan
		parts           []string
		decision        tags.CompositionDecision
		reading         *tags.CompositionReading
		reconstructible bool
	}
	judged := make([]judgedCandidate, len(candidates))
	var conflicts []analyzer.TagConflictCandidate
	for i, candidate := range candidates {
		cv := compoundVerdicts[candidate]
		fan := fans[candidate]
		parts := covers[i]
		var reading tags.ReconstructibilityReading
		if readings != nil {
			reading = readings[candidate]
		}
		features, readingRecord := compositionFeatures(parts, coverComplete[i], fan.DeferredSet(), partVerdicts, cv, promotedNames, reading)
		decision := tags.DecideComposition(features)
		judged[i] = judgedCandidate{
			cv:              cv,
			fan:             fan,
			parts:           parts,
			decision:        decision,
			reading:         readingRecord,
			reconstructible: features.Reconstructible,
		}
		if decision.Reason == tags.CompositionReasonConflictingEvidence {
			conflicts = append(conflicts, analyzer.TagConflictCandidate{
				Index:    len(conflicts),
				Compound: candidate,
				Class:    string(cv.Status),
				Parts:    conflictParts(parts, partVerdicts),
			})
		}
	}

	arbitration, err := a.arbitrateConflicts(ctx, conflicts, reqID)
	if err != nil {
		return nil, err
	}
	arbiterModel := a.config.ResolvedAdjudicatorLlm().Model

	for i, candidate := range candidates {
		jc := judged[i]
		cv := jc.cv
		fan := jc.fan
		parts := jc.parts
		decision := jc.decision
		arbitrated := false
		if arbitration[candidate] != "" && arbitration[candidate] != analyzer.TagConflictDefer {
			arbitrated = true
			switch arbitration[candidate] {
			case analyzer.TagConflictSplit:
				decision = tags.CompositionDecision{Disposition: tags.CompositionSplit, Reason: tags.CompositionReasonConflictArbitrated}
			case analyzer.TagConflictKeep:
				decision = tags.CompositionDecision{Disposition: tags.CompositionKeep, Reason: tags.CompositionReasonConflictArbitrated}
			}
			a.logger.Info(reqID, "tag split[%s]: arbitrated %s %q (action=%s arbiter=%s)",
				analyzer.TagSplitVersion, decision.Disposition, candidate, arbitration[candidate], analyzer.TagConflictVersion)
		}
		reconstructible := jc.reconstructible
		row := tags.CompositionRow{
			Candidate:       candidate,
			CriteriaVersion: analyzer.TagSplitVersion,
			Reconstructible: &reconstructible,
			Reading:         jc.reading,
		}
		switch decision.Disposition {
		case tags.CompositionSplit:
			valid := analyzer.SplitComponents(parts, filter)
			// a compound has at most MaxCompoundWords content segments, so a verdict with more surviving
			// components is malformed
			if len(valid) < 2 || len(valid) > tags.MaxCompoundWords {
				a.logger.Debug(reqID, "tag split[%s]: invalid components for %q proposed=%q",
					analyzer.TagSplitVersion, candidate, parts)
				row.Disposition = tags.CompositionKeep
				row.Reason = tags.CompositionReasonInvalidComponents
				row.Model = freshModel(cv)
				break
			}
			row.Disposition = tags.CompositionSplit
			row.Parts = valid
			if arbitrated {
				row.Reason, row.Model = tags.CompositionReasonConflictArbitrated, arbiterModel
			} else {
				row.Reason, row.Model = splitSource(cv)
			}
			a.logger.Info(reqID, "tag split[%s]: split %q → %q", analyzer.TagSplitVersion, candidate, valid)
		case tags.CompositionDrop:
			row.Disposition = tags.CompositionDrop
			row.Reason = decision.Reason
			row.Model = freshModel(cv)
			a.logger.Info(reqID, "tag split[%s]: drop %q (reason=%s)", analyzer.TagSplitVersion, candidate, row.Reason)
		default:
			row.Disposition = tags.CompositionKeep
			row.Reason = decision.Reason
			row.Model = freshModel(cv)
			if arbitrated {
				row.Reason, row.Model = tags.CompositionReasonConflictArbitrated, arbiterModel
			}
			if parts := alongsideCover(fan, liveNames, partVerdicts, filter); len(parts) > 0 {
				row.Parts = parts
			}
			a.logger.Info(reqID, "tag split[%s]: keep %q (reason=%s cached=%t)", analyzer.TagSplitVersion, candidate, row.Reason, cv.Cached)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// conflictParts pairs each judged constituent with its standalone verdict, so the arbiter sees which
// words the parts pass withheld.
func conflictParts(parts []string, verdicts map[string]PartVerdict) []analyzer.TagConflictPart {
	out := make([]analyzer.TagConflictPart, 0, len(parts))
	for _, part := range parts {
		v, ok := verdicts[part]
		out = append(out, analyzer.TagConflictPart{Term: part, Dimensional: ok && v.Dimensional && !v.Deferred})
	}
	return out
}

// arbitrateConflicts asks the conflict arbiter to resolve the compounds whose constituent verdicts
// disagree with the compound reading, returning the decided actions by candidate. An unavailable
// arbitration leaves the compound unresolved so its conflicting_evidence hold stands; credit exhaustion
// escapes so the caller pauses the batch.
func (a *Adjudicator) arbitrateConflicts(ctx context.Context, conflicts []analyzer.TagConflictCandidate, reqID string) (map[string]analyzer.TagConflictAction, error) {
	out := make(map[string]analyzer.TagConflictAction, len(conflicts))
	if len(conflicts) == 0 {
		return out, nil
	}
	results, err := a.runner.JudgeTagConflicts(ctx, conflicts)
	if err != nil {
		if isCreditError(err) {
			return nil, err
		}
		a.logger.Warn(reqID, "tag split[%s]: conflict arbitration unavailable: %v", analyzer.TagSplitVersion, err)
		return out, nil
	}
	for i, result := range results {
		if i >= len(conflicts) || !result.Action.Valid() {
			continue
		}
		out[conflicts[i].Compound] = result.Action
	}
	return out, nil
}

// ConjunctionComponents disposes of an explicit coordination compound with no adjudicator: it splits on the
// joint-tag grammar, folds each segment onto its store anchor, and validates the survivors under the
// component bounds, returning the validated components or nil when the name is not an explicit coordination
// or the survivors are malformed. The emission gate's conjunction fallback and the stored-compound sweep
// share it, so an adjudicator-free store decomposes a conjunction identically on both paths.
func ConjunctionComponents(candidate string, promotedNames map[string]string, liveNames map[string]struct{}, filter *analyzer.TagFilter) []string {
	segments := textnorm.SplitJointTag(candidate)
	if segments == nil {
		return nil
	}
	parts := analyzer.NormalizeTags(segments)
	for i, part := range parts {
		if anchor := tags.AnchoredFold(part, promotedNames, liveNames); anchor != "" && anchor != part {
			parts[i] = anchor
		}
	}
	valid := analyzer.SplitComponents(parts, filter)
	if len(valid) < 2 || len(valid) > tags.MaxCompoundWords {
		return nil
	}
	return valid
}

// conjunctionSplits is the no-adjudicator fallback: explicit coordination splits mechanically through the
// joint-tag grammar (fold-resolved and validated like a judged split), every other compound keeps whole
// under judge_unavailable. It persists nothing and writes only composition rows.
func (a *Adjudicator) conjunctionSplits(names, candidates []string, promotedNames map[string]string, liveNames map[string]struct{}, filter *analyzer.TagFilter, reqID string) ([]string, []tags.CompositionRow, error) {
	components := make(map[string][]string, len(candidates))
	dropped := make(map[string]bool, len(candidates))
	rows := make([]tags.CompositionRow, 0, len(candidates))
	for _, candidate := range candidates {
		row := tags.CompositionRow{Candidate: candidate, CriteriaVersion: analyzer.TagSplitVersion}
		if textnorm.SplitJointTag(candidate) == nil {
			row.Disposition = tags.CompositionKeep
			row.Reason = tags.CompositionReasonJudgeUnavailable
			a.logger.Info(reqID, "tag split[%s]: keep %q (reason=%s cached=false)", analyzer.TagSplitVersion, candidate, row.Reason)
			rows = append(rows, row)
			continue
		}
		valid := ConjunctionComponents(candidate, promotedNames, liveNames, filter)
		if valid == nil {
			row.Disposition = tags.CompositionKeep
			row.Reason = tags.CompositionReasonInvalidComponents
			a.logger.Info(reqID, "tag split[%s]: keep %q (reason=%s cached=false)", analyzer.TagSplitVersion, candidate, row.Reason)
			rows = append(rows, row)
			continue
		}
		components[candidate] = valid
		row.Disposition = tags.CompositionSplit
		row.Parts = valid
		row.Reason = tags.CompositionReasonConjunction
		a.logger.Info(reqID, "tag split[%s]: split %q → %q", analyzer.TagSplitVersion, candidate, valid)
		rows = append(rows, row)
	}
	return expandCandidates(names, components, dropped), rows, nil
}

// compositionFeatures derives a candidate's decision features and its composition row's audit evidence. The
// promoted-parts proxy answers only where the store cannot measure the cover — a compound with no extension
// still disposes on the prospective ladder — and a phrase-fold abstention holds only the phrase that
// abstained, not an unrelated compound.
func compositionFeatures(parts []string, coverComplete bool, deferred map[string]bool, verdicts map[string]PartVerdict, cv CompoundVerdict, promotedNames map[string]string, reading tags.ReconstructibilityReading) (tags.CompositionFeatures, *tags.CompositionReading) {
	var f tags.CompositionFeatures
	switch {
	case cv.Deferred:
		f.CompoundDeferred = true
	case cv.Status == "":
		f.JudgeUnavailable = true
	case cv.Status == analyzer.TagCompoundNamedUnit:
		f.CompoundNamedUnit = true
	case cv.Status == analyzer.TagCompoundComposition:
		f.CompoundComposition = true
	case cv.Status == analyzer.TagCompoundNoDimension:
		f.CompoundNoDimension = true
	}
	if cv.Disagreement {
		f.SampleDisagreement = true
	}

	allDimensional := coverComplete && len(parts) > 0
	for _, part := range parts {
		if deferred[part] {
			f.PartsDeferred = true
			allDimensional = false
			continue
		}
		v, ok := verdicts[part]
		if !ok {
			f.JudgeUnavailable = true
			allDimensional = false
			continue
		}
		if v.Disagreement {
			f.SampleDisagreement = true
		}
		switch {
		case v.Deferred:
			f.PartsDeferred = true
			allDimensional = false
		case !v.Dimensional:
			f.PartsNotDimensional = true
			allDimensional = false
		}
	}
	readingRecord := &tags.CompositionReading{Source: tags.ReconstructibilitySourceAbsent}
	if allDimensional {
		f.PartsDimensional = true
		if reading.State == tags.StateSufficient {
			band := tags.ClassifyReconstructibility(reading.State, reading.ExcessRatio, reading.DeficitRatio)
			f.Reconstructible = band == tags.ReconstructibilityFirm || band == tags.ReconstructibilityGray
			f.FarFromIntersection = band == tags.ReconstructibilityFar
			readingRecord = &tags.CompositionReading{
				Source:            tags.ReconstructibilitySourceSubstrate,
				Band:              string(band),
				State:             string(reading.State),
				Mass:              reading.CompoundMass,
				PartsIntersection: reading.PartsIntersection,
				Both:              reading.Both,
				Excess:            reading.Excess,
				Deficit:           reading.Deficit,
				ExcessRatio:       reading.ExcessRatio,
				DeficitRatio:      reading.DeficitRatio,
			}
		} else {
			f.Reconstructible = tags.AllPartsPromoted(parts, promotedNames)
			readingRecord = &tags.CompositionReading{Source: tags.ReconstructibilitySourceProxy}
		}
	}
	if !coverComplete && !f.PartsDeferred && !f.JudgeUnavailable && len(parts) > 0 {
		// no full multi-segment cover: the unit branch owns the decision
		f.PartsNotDimensional = true
	}
	return f, readingRecord
}

// ruleExpansion applies the recorded operator split rules to name lists for one emission. It caches every
// rule it has looked up, so a name is queried once however many lists it appears in, and it substitutes each
// distinct name at most once per list expansion, so a rule chained through another rule's parts resolves to
// its final parts while a cyclic rule degrades to the names reached before the cycle repeats instead of
// looping.
type ruleExpansion struct {
	queries *database.Queries
	logger  *log.Logger
	rules   map[string][]string
	queried map[string]bool
}

func (a *Adjudicator) newRuleExpansion() *ruleExpansion {
	return &ruleExpansion{
		queries: a.queries,
		logger:  a.logger,
		rules:   make(map[string][]string),
		queried: make(map[string]bool),
	}
}

// expand rewrites a name list under the recorded rules to a fixpoint: a ruled name is replaced in place by
// its recorded parts, first-seen order and deduplicated, and the parts a substitution introduces are checked
// again. Each distinct name is substituted at most once, which bounds the work. The input is returned
// unchanged when no rule applies; a non-nil error is returned only when a rule lookup fails.
func (e *ruleExpansion) expand(ctx context.Context, names []string, reqID string) ([]string, error) {
	out := names
	substituted := make(map[string]bool)
	for {
		if err := e.prefetch(ctx, out); err != nil {
			return nil, err
		}

		next := make([]string, 0, len(out))
		seen := make(map[string]bool, len(out))
		changed := false
		for _, name := range out {
			key := tags.StoredName(name)
			parts, ruled := e.rules[key]
			if ruled && substituted[key] {
				// a second occurrence of the same stored name is dropped rather than kept: the list must never carry
				// a ruled name whose substitution already happened, or a variant spelling would survive
				continue
			}
			if !ruled {
				if !seen[name] {
					seen[name] = true
					next = append(next, name)
				}
				continue
			}
			substituted[key] = true
			changed = true
			e.logger.Info(reqID, "tag split[%s]: apply operator rule %q → %q",
				analyzer.TagSplitVersion, name, parts)
			for _, part := range parts {
				if seen[part] {
					continue
				}
				seen[part] = true
				next = append(next, part)
			}
		}
		if !changed {
			return out, nil
		}
		out = next
	}
}

// prefetch looks up the recorded rules for every name not yet queried in one batch, so callers expanding
// several lists pay one query per fixpoint wave instead of one per list.
func (e *ruleExpansion) prefetch(ctx context.Context, names []string) error {
	pending := make([]string, 0, len(names))
	pendingKeys := make(map[string]bool, len(names))
	for _, name := range names {
		key := tags.StoredName(name)
		if key == "" || e.queried[key] || pendingKeys[key] {
			continue
		}
		pendingKeys[key] = true
		pending = append(pending, name)
	}
	if len(pending) == 0 {
		return nil
	}
	for _, name := range pending {
		e.queried[tags.StoredName(name)] = true
	}
	rules, err := tags.OperatorSplitsForNames(ctx, e.queries, pending)
	if err != nil {
		return err
	}
	maps.Copy(e.rules, rules)
	return nil
}

// expandDerived applies the recorded rules to the names the split gate derives after its entry pass: a
// judged split's components, a kept compound's alongside parts, and the composition rows' parts are emitted
// as the gate decided them, so a rule recorded for one of them would otherwise re-birth the ruled compound
// whole. The alongside map and every row's parts are rewritten in place; the expanded flat list is returned.
// The derived names share the entry pass's query cache and are prefetched together, so the query count does
// not grow with the number of kept compounds. A non-nil error is returned only when a rule lookup fails.
func (e *ruleExpansion) expandDerived(ctx context.Context, names []string, alongside map[string][]string, rows []tags.CompositionRow, reqID string) ([]string, error) {
	derived := make([]string, 0, len(names))
	derived = append(derived, names...)
	for _, parts := range alongside {
		derived = append(derived, parts...)
	}
	for _, row := range rows {
		derived = append(derived, row.Parts...)
	}
	if err := e.prefetch(ctx, derived); err != nil {
		return nil, err
	}
	expanded, err := e.expand(ctx, names, reqID)
	if err != nil {
		return nil, err
	}
	for compound, parts := range alongside {
		expandedParts, err := e.expand(ctx, parts, reqID)
		if err != nil {
			return nil, err
		}
		alongside[compound] = expandedParts
	}
	for i := range rows {
		expandedParts, err := e.expand(ctx, rows[i].Parts, reqID)
		if err != nil {
			return nil, err
		}
		rows[i].Parts = expandedParts
	}
	return expanded, nil
}

// RuledParts returns each ruled name's recorded operator split parts, keyed by the store's name recipe and
// expanded to a fixpoint so a chained rule resolves fully. Names without a rule are absent from the result,
// and a non-nil error is returned only when a rule lookup fails. It is the post-identity guard's entry
// point, which must apply the split gate's rules to the names identity resolved; passing every candidate
// name in one call resolves chains shared between names with a single set of rule lookups.
func (a *Adjudicator) RuledParts(ctx context.Context, names []string, reqID string) (map[string][]string, error) {
	expander := a.newRuleExpansion()
	if err := expander.prefetch(ctx, names); err != nil {
		return nil, err
	}
	landings := make([]string, 0, len(expander.rules))
	for landing := range expander.rules {
		landings = append(landings, landing)
	}
	partsByLanding := make(map[string][]string, len(landings))
	for _, landing := range landings {
		parts, err := expander.expand(ctx, []string{landing}, reqID)
		if err != nil {
			return nil, err
		}
		partsByLanding[landing] = parts
	}
	return partsByLanding, nil
}

// expandCandidates applies the split expansions and drops to the tag list in place, deduplicating; split
// components replace their compound, dropped compounds leave, and every other name passes through.
func expandCandidates(names []string, components map[string][]string, dropped map[string]bool) []string {
	if len(components) == 0 && len(dropped) == 0 {
		return names
	}
	out := make([]string, 0, len(names)+len(components))
	seen := make(map[string]bool, len(names))
	for _, t := range names {
		if dropped[t] {
			continue
		}
		segments, ok := components[t]
		if !ok {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
			continue
		}
		for _, segment := range segments {
			if seen[segment] {
				continue
			}
			seen[segment] = true
			out = append(out, segment)
		}
	}
	return out
}

// Fan is one candidate's decomposition fan: its content words, the applied form of every fan segment (a
// content word or a contiguous bigram; a segment is absent when it is a dropped time designation), and the
// content words whose phrase-context fold abstained.
type Fan struct {
	Content  []string
	Resolved map[string]string
	deferred []string
}

// DeferredSet returns the fan's abstained words as a set the per-candidate disposition reads, so a hold
// stays scoped to the phrase that abstained rather than leaking through the shared value-keyed verdict map;
// nil when the fan has none.
func (f Fan) DeferredSet() map[string]bool {
	if len(f.deferred) == 0 {
		return nil
	}
	set := make(map[string]bool, len(f.deferred))
	for _, word := range f.deferred {
		set[word] = true
	}
	return set
}

// Resolve adapts the fan to the cover scan: a fan span resolves to its applied name when the store already
// holds that resolved form (a store value is a value by definition) or the parts pass judged the resolved
// segment dimensional and not deferred; every other span reports not-usable. A word this fan's own
// phrase-context fold abstained on is not usable even when the parts pass called it dimensional, so an
// abstention in one phrase never lends a cover to another compound that shares the word.
func (f Fan) Resolve(storeKeys map[string]struct{}, verdicts map[string]PartVerdict) func(string) (string, bool) {
	deferred := f.DeferredSet()
	return func(span string) (string, bool) {
		resolved, ok := f.Resolved[span]
		if !ok || resolved == "" || deferred[resolved] {
			return "", false
		}
		if _, stored := storeKeys[tags.Key(resolved)]; stored {
			return resolved, true
		}
		v, ok := verdicts[resolved]
		if ok && v.Dimensional && !v.Deferred {
			return resolved, true
		}
		return "", false
	}
}

// FlatResolved returns the candidate's resolved content words in order, dropping the ones no resolution
// reached; it is the flat reading the unit branch's deferred/unavailable scans consume.
func (f Fan) FlatResolved() []string {
	out := make([]string, 0, len(f.Content))
	for _, w := range f.Content {
		if resolved := f.Resolved[w]; resolved != "" {
			out = append(out, resolved)
		}
	}
	return out
}

// buildFan builds the fan resolution from position-aligned resolved singles (tags.ResolvedContent): a word
// carries its single, and every bigram the shared seam accepts (tags.ResolvedBigrams) is literal. A nil or
// short singles slice leaves the matching content words unresolved, so a caller with no resolutions passes
// nil.
func buildFan(content, singles []string, liveNames map[string]struct{}) Fan {
	resolved := make(map[string]string, len(content)*2)
	for i, word := range content {
		if i < len(singles) && singles[i] != "" {
			resolved[word] = singles[i]
		}
	}
	for _, bigram := range tags.ResolvedBigrams(content, singles, liveNames) {
		resolved[bigram] = bigram
	}
	return Fan{Content: content, Resolved: resolved}
}

// phraseFoldKeys returns the residual phrase-context fold keys a candidate's words raise: every content word
// whose own single is unresolved (not time-dropped, not mechanically folded) and whose primary-sense base is
// not live while another attested base is.
func phraseFoldKeys(content, singles []string, phrase string, liveNames map[string]struct{}) []PhraseFoldKey {
	var keys []PhraseFoldKey
	for i, word := range content {
		if i >= len(singles) || singles[i] == "" || singles[i] != word {
			continue
		}
		for _, anchor := range tags.ResidualFoldAnchors(word, liveNames) {
			keys = append(keys, PhraseFoldKey{Phrase: phrase, Part: word, Anchor: anchor})
		}
	}
	return keys
}

// applyPhraseFolds completes a fan's singles with its residual phrase-context folds: a word the caller left
// unresolved is folded onto its anchor on a confirmed answer, and a deferral leaves it unresolved and
// reports it deferred, so the compound holds for review instead of landing on a wrong tag. A word with
// several live sibling senses is asked once per anchor in this phrase; a single confirmed fold resolves it,
// competing confirmations or any abstention defer it, and answers with no confirmed fold leave it in its own
// sense. The returned singles and deferred words are what the caller's fan carries.
func applyPhraseFolds(content, singles []string, phrase string, verdicts map[PhraseFoldKey]PhraseFoldVerdict, liveNames map[string]struct{}) (resolved, deferred []string) {
	resolved = singles
	for i, word := range content {
		if i >= len(resolved) || resolved[i] == "" || resolved[i] != word {
			continue
		}
		anchors := tags.ResidualFoldAnchors(word, liveNames)
		switch {
		case len(anchors) > 1:
			// every anchor was asked in this phrase's own call; the word resolves only when exactly one
			// anchor is confirmed, and missing answers stay deferred like a single-anchor abstention
			folded, conflict, answered := "", false, 0
			for _, anchor := range anchors {
				v, ok := verdicts[PhraseFoldKey{Phrase: phrase, Part: word, Anchor: anchor}]
				if !ok {
					continue
				}
				answered++
				switch {
				case v.Deferred:
					conflict = true
				case v.Fold:
					if folded != "" && folded != anchor {
						conflict = true
					}
					folded = anchor
				}
			}
			switch {
			case conflict || answered < len(anchors):
				deferred = append(deferred, word)
			case folded != "":
				resolved[i] = folded
			}
		case len(anchors) == 1:
			v := verdicts[PhraseFoldKey{Phrase: phrase, Part: word, Anchor: anchors[0]}]
			switch {
			case v.Fold:
				resolved[i] = anchors[0]
			case v.Deferred:
				deferred = append(deferred, word)
			}
		}
	}
	return resolved, deferred
}

// seedStoreValues marks every resolved segment the store already holds as dimensional in the parts-verdict
// map: a store value is a value by definition, so its cover span needs no parts verdict.
func seedStoreValues(verdicts map[string]PartVerdict, fans []Fan, storeKeys map[string]struct{}) {
	for _, fan := range fans {
		for _, resolved := range fan.Resolved {
			if resolved == "" {
				continue
			}
			if _, stored := storeKeys[tags.Key(resolved)]; !stored {
				continue
			}
			if _, ok := verdicts[resolved]; !ok {
				verdicts[resolved] = PartVerdict{Dimensional: true}
			}
		}
	}
}

// coverParts returns the segments the composition decision reads for a fan: the coarsest cover's segments
// when the fan has a full multi-segment cover, otherwise the fan's flat resolved content for the unit
// branch's deferred/unavailable reads. The boolean reports whether a full cover exists.
func coverParts(fan Fan, storeKeys map[string]struct{}, verdicts map[string]PartVerdict) (parts []string, coverComplete bool) {
	cover := tags.GreedyCover(fan.Content, fan.Resolve(storeKeys, verdicts), false)
	if len(cover) >= 2 {
		return cover, true
	}
	return fan.FlatResolved(), false
}

// resolveFan derives the judged candidate's fan and completes it with the residual phrase-context folds: the
// words that raise a fold question are asked together, a confirmed answer folds the word onto its anchor,
// and an abstention defers it so the compound holds for review. Returns a non-nil error only for credit
// exhaustion.
func (a *Adjudicator) resolveFan(ctx context.Context, store *VerdictStore, candidate string, promotedNames map[string]string, liveNames map[string]struct{}, docId int64, reqID string) (Fan, error) {
	content, singles := tags.ResolvedContent(candidate, promotedNames, liveNames)
	if tags.IsPeriodClass(tags.HouseForm(candidate)) {
		// a period is valid by fiat and does not decompose: its fan carries no resolved segments
		return buildFan(content, nil, liveNames), nil
	}
	phrase := tags.HouseForm(candidate)
	keys := phraseFoldKeys(content, singles, phrase, liveNames)
	var deferred []string
	if len(keys) > 0 {
		verdicts, err := store.PhraseFolds(ctx, keys, docId, reqID)
		if err != nil {
			return Fan{}, err
		}
		singles, deferred = applyPhraseFolds(content, singles, phrase, verdicts, liveNames)
	}
	fan := buildFan(content, singles, liveNames)
	fan.deferred = deferred
	return fan, nil
}

// alongsideCover returns the parts a kept compound applies alongside itself: the greedy longest-leftmost
// partial cover over the fan's usable spans, validated by the per-document filter. A span no parts verdict
// or store value supports is skipped, so a covered bigram applies whole and a bare covered word applies on
// its own.
func alongsideCover(fan Fan, storeKeys map[string]struct{}, verdicts map[string]PartVerdict, filter *analyzer.TagFilter) []string {
	return analyzer.SplitComponents(tags.GreedyCover(fan.Content, fan.Resolve(storeKeys, verdicts), true), filter)
}

// storedCoverage returns the judged-dimensional parts each store-existing decided keep applies alongside
// itself, keyed by the emitted compound name, reading part verdicts from the persisted cache only: a stored
// compound gets its parts applied on every emission without model calls, so coverage is idempotent and a
// failed cache read simply retries next time. The map is empty when there is nothing to apply, and every
// application is logged at info so the emission's review can see it.
func (a *Adjudicator) storedCoverage(ctx context.Context, skipped []string, promotedNames map[string]string, liveNames map[string]struct{}, filter *analyzer.TagFilter, reqID string) map[string][]string {
	alongsideByCompound := make(map[string][]string)
	if len(skipped) == 0 {
		return alongsideByCompound
	}
	fans := make(map[string]Fan, len(skipped))
	seenValues := make(map[string]bool)
	var values []string
	for _, name := range skipped {
		content, singles := tags.ResolvedContent(name, promotedNames, liveNames)
		fan := buildFan(content, singles, liveNames)
		fans[name] = fan
		for _, seg := range tags.DeriveSegments(name) {
			resolved := fan.Resolved[seg]
			if resolved == "" || seenValues[resolved] {
				continue
			}
			seenValues[resolved] = true
			values = append(values, resolved)
		}
	}
	cached := readCachedPartVerdicts(ctx, a.queries, a.logger, values, reqID)
	for _, name := range skipped {
		fan := fans[name]
		// a cached verdict drives the alongside application; a segment without one (never judged, or a
		// criteria-version bump) is a coverage gap the review queue must see rather than a silent omission;
		// with a warning logged here, the durable pending-coverage accounting belongs to the completeness audit.
		for _, resolved := range fan.Resolved {
			if resolved == "" {
				continue
			}
			if _, stored := liveNames[tags.Key(resolved)]; stored {
				continue
			}
			if _, ok := cached[resolved]; !ok {
				a.logger.Warn(reqID, "tag split[%s]: %q part %q has no cached verdict, pending coverage (store_existing)",
					analyzer.TagSplitVersion, name, resolved)
			}
		}
		parts := alongsideCover(fan, liveNames, cached, filter)
		if len(parts) == 0 {
			continue
		}
		alongsideByCompound[name] = parts
		a.logger.Info(reqID, "tag split[%s]: keep %q applies parts %q alongside (store_existing)",
			analyzer.TagSplitVersion, name, parts)
	}
	return alongsideByCompound
}

// withAlongside returns the tag list with each kept compound's alongside parts inserted immediately after
// it, first-seen order and deduplicated: a compound absent from the list (dropped or split) cannot carry
// parts, and a part already present is not repeated.
func withAlongside(names []string, alongsideByCompound map[string][]string) []string {
	if len(alongsideByCompound) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		for _, part := range alongsideByCompound[name] {
			if seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

// splitSource names a split decision's verdict source and the model that judged it: a cached compound
// verdict has no fresh call behind it and no model; a fresh judge call carries its model. Exported so the
// stored-compound sweep records the same verdict source the emission gate does.
func splitSource(cv CompoundVerdict) (reason, model string) {
	if cv.Cached {
		return tags.CompositionReasonCached, ""
	}
	return tags.CompositionReasonJudge, cv.Model
}

// freshModel is the model a composition row records: the judge's model for a fresh verdict, empty for a
// cached one. Exported so the stored-compound sweep records the same model the emission gate does.
func freshModel(cv CompoundVerdict) string {
	if cv.Cached {
		return ""
	}
	return cv.Model
}

// ApplyDeletedTagPolicy drops a tag list's blocked names: an operator deletion lands in the blocklist
// and enrichment cannot resurrect it. The result is deduplicated.
func (a *Adjudicator) ApplyDeletedTagPolicy(tags []string, blocklist map[string]struct{}, reqID string) []string {
	if len(blocklist) == 0 {
		return tags
	}

	out := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if _, ok := blocklist[tag]; ok {
			a.logger.Info(reqID, "deleted tag policy: dropping %q — the tag was deleted by an operator", tag)
			continue
		}
		if seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, tag)
	}
	return out
}

// isCreditError reports whether err carries the provider account's
// credit-exhaustion failure, the one class that pauses the batch.
func isCreditError(err error) bool {
	var credErr *analyzer.InsufficientCreditsError
	return errors.As(err, &credErr)
}

// bandPair carries the verdict provenance a stored pair row needs: the judge's answer and whether it
// came from the cache.
type bandPair struct {
	verdict types.TagVerdict
	model   string
	cached  bool
}

func (a *Adjudicator) writeVerdictEvent(ctx context.Context, docId int64, d policy.Decision, bp *bandPair, reqID string) {
	var verdictModel sql.NullString
	if !bp.cached {
		verdictModel = sql.NullString{String: bp.model, Valid: bp.model != ""}
	}
	n, err := a.queries.InsertTagVerdictEvent(ctx, database.InsertTagVerdictEventParams{
		DocumentID:    docId,
		Query:         textnorm.NormalizeTag(d.Query),
		Target:        textnorm.NormalizeTag(d.Target),
		Sim:           d.Sim,
		Verdict:       bp.verdict,
		VerdictModel:  verdictModel,
		PolicyVersion: policy.Version,
	})
	if err != nil {
		a.logger.Error(reqID, "tag verdict event insert failed: %v", err)
		return
	}
	if n > 0 || bp.cached {
		return
	}

	rows, err := a.queries.LatestTagVerdictsForPairs(ctx, database.LatestTagVerdictsForPairsParams{
		PolicyVersion: policy.Version,
		Queries:       []string{d.Query},
		Targets:       []string{d.Target},
	})
	if err != nil {
		a.logger.Error(reqID, "tag verdict cache re-read after conflict failed: %v", err)
		return
	}
	if len(rows) == 0 || !rows[0].Verdict.Valid() {
		return
	}
	bp.verdict = rows[0].Verdict
	bp.cached = true
	if rows[0].VerdictModel.Valid {
		bp.model = rows[0].VerdictModel.String
	}
	if _, err := a.queries.InsertTagVerdictEvent(ctx, database.InsertTagVerdictEventParams{
		DocumentID:    docId,
		Query:         textnorm.NormalizeTag(d.Query),
		Target:        textnorm.NormalizeTag(d.Target),
		Sim:           d.Sim,
		Verdict:       bp.verdict,
		VerdictModel:  sql.NullString{},
		PolicyVersion: policy.Version,
	}); err != nil {
		a.logger.Error(reqID, "tag verdict event insert failed: %v", err)
	}
}

type novelTag struct {
	emitted    string
	category   string
	haveDetail bool
	bestSim    float64
	haveSim    bool
	kbInjected bool
}

// features reads the deterministic signals; a missing detail or similarity is absence of evidence, not
// a failing signal (docs/specs/tags/definition.md §6.5).
func (n *novelTag) features() tags.AdmissionFeatures {
	return tags.AdmissionFeatures{
		CategoryOther: n.haveDetail && n.category == analyzer.TagCategoryOther,
		NoAnchor:      n.haveSim && n.bestSim < tagQualityNoAnchorSimilarity,
	}
}

// promptCategory is the category the judge sees: an unannotated emission
// presents as other, while the feature stays absent.
func (n *novelTag) promptCategory() string {
	if !n.haveDetail {
		return analyzer.TagCategoryOther
	}
	return n.category
}

// DecisionFromStored re-derives the admission decision from a cached
// quality event row: rows carrying the current rubric re-run
// tags.DecideAdmission over the stored judge answers plus whatever
// deterministic features the caller has (callers without an emission
// context pass a zero set); rows predating the rubric fall back to their
// pass flag until the store reset wipes them.
func DecisionFromStored(criteria json.RawMessage, pass bool, features tags.AdmissionFeatures) tags.AdmissionDecision {
	var c analyzer.TagQualityCriteria
	if err := json.Unmarshal(criteria, &c); err == nil {
		if r, ok := c.Result(); ok {
			return tags.DecideAdmission(JudgeFeatures(r, features))
		}
	}
	if pass {
		return tags.AdmissionDecision{Outcome: tags.AdmissionAdmit, Reason: reasonLegacyPass}
	}
	return tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: reasonLegacyReject}
}

// JudgeFeatures folds the judge's rubric answers into a feature set; the judge slots — the composition
// ownership marker included — are overwritten, and the deterministic features pass through as given.
// Callers without an emission context pass a zero set.
func JudgeFeatures(r analyzer.TagQualityResult, f tags.AdmissionFeatures) tags.AdmissionFeatures {
	f.SubjectMatter = r.SubjectMatter
	f.Dimension = r.Dimension
	f.PersonClass = r.PersonClass
	f.Atomic = r.Atomic
	f.NotFormGenre = r.NotFormGenre
	f.JudgeDefer = r.Defer
	f.CompositionKept = r.CompositionKept
	return f
}

// RetireKBNotSubject reads cached rubric answers and reports whether the knowledge-base subject-matter
// retire condition holds for the value: the value is a KB nomination, the judge answered it is not a
// subject matter, and the judge did not abstain. Rows with incomplete criteria never fire, so a missing
// answer is absence of evidence, not a retirement.
func RetireKBNotSubject(kb bool, criteria json.RawMessage) bool {
	r, ok := storedQualityResult(criteria)
	return ok && tags.KBNotSubjectRetire(kb, r.SubjectMatter, r.Defer)
}

// storedQualityResult reads a cached verdict's rubric answers; the second return is false when the row's
// criteria are incomplete or unreadable, in which case the legacy pass/reject fallback decides and no
// subject-matter answer exists to override.
func storedQualityResult(criteria json.RawMessage) (analyzer.TagQualityResult, bool) {
	var c analyzer.TagQualityCriteria
	if err := json.Unmarshal(criteria, &c); err != nil {
		return analyzer.TagQualityResult{}, false
	}
	return c.Result()
}

func marshalTagQualityCriteria(r analyzer.TagQualityResult) json.RawMessage {
	data, err := json.Marshal(r.Criteria())
	if err != nil {
		return json.RawMessage("{}")
	}
	return data
}

func tagQualityCriteriaLog(criteria json.RawMessage) string {
	var c analyzer.TagQualityCriteria
	if err := json.Unmarshal(criteria, &c); err != nil {
		return "unknown"
	}
	return c.String()
}

// logAdmission journals every decided candidate: admits at DEBUG,
// rejections and defers at INFO where the reason matters. The model
// label reads cached when no fresh judge call produced the verdict.
func (a *Adjudicator) logAdmission(reqID, name, source string, d tags.AdmissionDecision, criteria json.RawMessage, model string) {
	if model == "" {
		model = "cached"
	}
	level := a.logger.Info
	if d.Outcome == tags.AdmissionAdmit {
		level = a.logger.Debug
	}
	level(reqID, "tagquality[%s]: %s %q (reason=%s source=%s model=%s criteria=%s)",
		analyzer.TagQualityVersion, d.Outcome, name, d.Reason, source, model, tagQualityCriteriaLog(criteria))
}

// decideQuality decides one freshly judged candidate and logs the resulting decision, so the caller can
// record a rejection or a kept decision. A KB-injected candidate the judge answers is not a subject matter
// is retired before anything is recorded: no verdict row is written, no decision is stored, and the caller
// drops the name from the candidate list, so it enters no later gate. The retire reads this document's
// reply — the judge's own abstention, never the parts-pass verdict stamped onto the result.
func (a *Adjudicator) decideQuality(ctx context.Context, docId int64, n *novelTag, r analyzer.TagQualityResult, judgeDefer bool, model, reqID string) tags.AdmissionDecision {
	if tags.KBNotSubjectRetire(n.kbInjected, r.SubjectMatter, judgeDefer) {
		decision := tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: ReasonKBNotSubject}
		a.logAdmission(reqID, n.emitted, "judge", decision, marshalTagQualityCriteria(r), model)
		return decision
	}
	outcome := tags.DecideAdmission(JudgeFeatures(r, n.features()))
	pass, criteria, finalModel := a.writeTagQualityEvent(ctx, docId, n.emitted, marshalTagQualityCriteria(r), outcome.Outcome == tags.AdmissionAdmit, outcome.Outcome.String(), model, reqID)
	decision := DecisionFromStored(criteria, pass, n.features())
	a.logAdmission(reqID, n.emitted, "judge", decision, criteria, finalModel)
	return decision
}

// ResolveLanguages is the language guard: it detects non-English values that are not
// already in the store and routes each through the judged translation to its English canonical form,
// rewriting the analysis's tags and tag details so the English name flows through identity and admission
// as any English name. A value the judge returns unchanged is already English — including technical
// jargon the dictionary misses — and stays; an uncertain, failed, or missing translation leaves the value
// in place and returns it in the pending set, so the quality gate holds it for review instead of admitting
// it plain. Without an adjudicator the guard is inert (nothing can be translated or deferred). storeKeys
// is the store's Key-keyed name set; a stored value is never re-translated.
func (a *Adjudicator) ResolveLanguages(ctx context.Context, analysis *tools.ContentAnalysisResult, storeKeys map[string]struct{}, reqID string) (map[string]struct{}, error) {
	if !a.runner.HasTagAdjudicator() {
		return nil, nil
	}
	var flagged []string
	seen := make(map[string]bool, len(analysis.Tags))
	for _, name := range analysis.Tags {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if _, stored := storeKeys[tags.Key(name)]; stored {
			continue
		}
		if tags.DetectNonEnglish(name) {
			flagged = append(flagged, name)
		}
	}
	if len(flagged) == 0 {
		return nil, nil
	}

	translations := make(map[string]string, len(flagged))
	pending := make(map[string]struct{})
	// a translation is new text the emission filter never saw; the bare filter re-applies the tag bounds
	translationFilter := analyzer.NewTagFilter(nil, nil, nil)
	for start := 0; start < len(flagged); start += verdictBatchSize {
		end := min(start+verdictBatchSize, len(flagged))
		batch := flagged[start:end]
		results, err := a.runner.JudgeTagTranslations(ctx, batch)
		missing := make(map[int]bool)
		if err != nil {
			if isCreditError(err) {
				return nil, err
			}
			var incomplete *analyzer.IncompleteReplyError
			if !errors.As(err, &incomplete) {
				a.logger.Warn(reqID, "taglanguage[%s]: translation failed for %q, deferring them: %v", analyzer.TagTranslationVersion, batch, err)
				for _, name := range batch {
					pending[name] = struct{}{}
				}
				continue
			}
			missing = incomplete.MissingSet()
		}
		for i, name := range batch {
			if missing[i] || i >= len(results) {
				pending[name] = struct{}{}
				continue
			}
			r := results[i]
			translated := strings.TrimSpace(r.Translation)
			switch {
			case r.Defer || translated == "":
				pending[name] = struct{}{}
			case strings.EqualFold(translated, name):
				// already English; the judge confirmed the jargon
			default:
				house := tags.HouseForm(translated)
				if !translationFilter.Accept(house) {
					a.logger.Warn(reqID, "taglanguage[%s]: translation %q → %q fails the tag bounds, holding for review",
						analyzer.TagTranslationVersion, name, house)
					pending[name] = struct{}{}
					continue
				}
				translations[name] = house
			}
		}
	}

	if len(translations) > 0 {
		out := make([]string, 0, len(analysis.Tags))
		seenOut := make(map[string]bool, len(analysis.Tags))
		for _, name := range analysis.Tags {
			resolved := name
			if t, ok := translations[name]; ok {
				resolved = t
				a.logger.Info(reqID, "taglanguage[%s]: translate %q → %q", analyzer.TagTranslationVersion, name, resolved)
			}
			if resolved == "" || seenOut[resolved] {
				continue
			}
			seenOut[resolved] = true
			out = append(out, resolved)
		}
		for i := range analysis.TagDetails {
			if t, ok := translations[textnorm.NormalizeTag(analysis.TagDetails[i].Term)]; ok {
				analysis.TagDetails[i].Term = t
			}
		}
		analysis.Tags = out
	}
	return pending, nil
}

// TagQualityInput is the per-document input the quality gate decides over: the analysis whose tags are
// filtered, the matcher decisions, the store names a candidate is checked against, the document text the
// subject-matter criterion reads, the document id, the names the language guard's ForceDefer holds for
// review, the knowledge-base-nominated names (KBInjected), and the compounds the composition gate decided
// to keep whole (CompositionKept), both keyed by the plan's output names. A CompositionKept name's dimension
// question is already answered, so the parts pass neither judges nor stamps it.
type TagQualityInput struct {
	Analysis        *tools.ContentAnalysisResult
	Decisions       []policy.Decision
	DBNames         map[string]struct{}
	ReducedText     string
	DocID           int64
	ForceDefer      map[string]struct{}
	KBInjected      map[string]struct{}
	CompositionKept map[string]struct{}
}

// ApplyTagQuality filters the analysis's tags through the admission decision: each novel candidate's
// features — the parts pass's dimension verdict plus the judge's rubric answers (cached or fresh) and the
// emission's deterministic signals — resolve through tags.DecideAdmission. The parts pass owns that
// dimension question alone, so the gate resolves each uncached candidate's dimension verdict from the
// shared parts cache and stamps it; an absent or abstained verdict defers rather than counting as a false
// answer. A compound in CompositionKept is the exception: the composition gate's keep already answered the
// dimension question, so the gate stamps composition_keep and never builds or reads the parts store for it.
// A name in ForceDefer is held for review and never admitted plain. A KB-injected candidate the judge
// answers is not a subject matter of the document is retired on either the cached or the fresh path:
// the injection carries no document-emission evidence for the gray band to weigh, so the judge's answer is
// the only aboutness evidence there is. The retire records no verdict row and, on the cached path, deletes
// the name's recorded verdicts, so the name leaves the list and a later document judges it fresh. Rejected
// tags are dropped from the returned list; deferred and admitted tags are both kept, and every kept novel
// name's decision is returned so the caller can drive promotion. A missing judge, judge failure, or context
// cancellation keeps the tags, born provisional with a defer decision; a partial judge reply salvages its
// returned entries and defers only the missing indices; a credit-exhaustion failure is the only error
// returned, so the caller can pause the batch.
func (a *Adjudicator) ApplyTagQuality(ctx context.Context, in TagQualityInput, reqID string) ([]string, map[string]tags.AdmissionDecision, error) {
	analysis := in.Analysis
	decisions := in.Decisions
	dbNames := in.DBNames
	reducedText := in.ReducedText
	docId := in.DocID
	forceDefer := in.ForceDefer
	kbInjected := in.KBInjected
	compositionKept := in.CompositionKept
	typedByTerm := make(map[string]analyzer.TagDetail, len(analysis.TagDetails))
	for _, d := range analysis.TagDetails {
		typedByTerm[textnorm.NormalizeTag(d.Term)] = d
	}
	simByOutput := make(map[string]float64, len(decisions))
	for _, d := range decisions {
		if _, ok := simByOutput[d.Output]; !ok {
			simByOutput[d.Output] = d.Sim
		}
	}

	rejected := make(map[string]bool)
	decided := make(map[string]tags.AdmissionDecision)
	seenNovel := make(map[string]bool)
	var novels []*novelTag
	for _, out := range analysis.Tags {
		if out == "" {
			continue
		}
		if _, ok := dbNames[out]; ok {
			continue
		}
		if seenNovel[out] {
			continue
		}
		seenNovel[out] = true
		if _, held := forceDefer[out]; held {
			// a detected non-English value the language guard could not translate is held for review,
			// never admitted plain
			decided[out] = tags.AdmissionDecision{Outcome: tags.AdmissionDefer, Reason: reasonLanguageReview}
			a.logger.Info(reqID, "taglanguage[%s]: defer %q to review (non-English, untranslated)", analyzer.TagTranslationVersion, out)
			continue
		}
		_, kbNominated := kbInjected[out]
		n := &novelTag{emitted: out, kbInjected: kbNominated}
		if d, ok := typedByTerm[out]; ok {
			n.category, n.haveDetail = d.Category, true
		}
		if sim, ok := simByOutput[out]; ok && sim > 0 {
			n.bestSim, n.haveSim = sim, true
		}
		novels = append(novels, n)
	}

	var uncached []*novelTag
	if len(novels) > 0 {
		keys := make([]string, len(novels))
		for i, n := range novels {
			keys[i] = n.emitted
		}
		rows, err := a.queries.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      keys,
		})
		if err != nil {
			a.logger.Error(reqID, "tag quality cache lookup failed: %v", err)
		}
		cached := make(map[string]database.LatestTagQualityEventsForNamesRow, len(rows))
		for _, row := range rows {
			cached[row.TagName] = row
		}
		for _, n := range novels {
			row, ok := cached[n.emitted]
			if !ok {
				uncached = append(uncached, n)
				continue
			}
			if RetireKBNotSubject(n.kbInjected, row.Criteria) {
				// the retire takes the evidence with it: no cache-applied row is written and every recorded verdict
				// row for this name is deleted, so the name leaves the list and a later document judges it fresh
				if _, err := a.queries.DeleteQualityEventsByName(ctx, []string{textnorm.NormalizeTag(n.emitted)}); err != nil {
					a.logger.Error(reqID, "tag quality event delete failed: %v", err)
				}
				decision := tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: ReasonKBNotSubject}
				a.logAdmission(reqID, n.emitted, "cache", decision, row.Criteria, row.VerdictModel.String)
				rejected[n.emitted] = true
				continue
			}
			decision := DecisionFromStored(row.Criteria, row.Pass, n.features())
			a.writeTagQualityEvent(ctx, docId, n.emitted, row.Criteria, row.Pass, row.Outcome.String, "", reqID)
			a.logAdmission(reqID, n.emitted, "cache", decision, row.Criteria, row.VerdictModel.String)
			if decision.Outcome == tags.AdmissionReject {
				rejected[n.emitted] = true
				continue
			}
			decided[n.emitted] = decision
		}
	}

	var dimensionVerdicts map[string]PartVerdict
	if len(uncached) > 0 && a.runner.HasTagAdjudicator() {
		// the parts pass owns the dimension question: resolve each uncached novel name's dimension verdict
		// from the shared parts cache, judging the misses, and stamp it onto the full quality result so the
		// admission decision reads one verdict only, never two. Without an adjudicator there is no verdict
		// to read, so the stamp abstains and the whole quality result defers. A composition-owned name is left
		// out: its whole-phrase verdict is not the question's owner and its phrase is not part of the split
		// gate's fan.
		names := make([]string, 0, len(uncached))
		for _, n := range uncached {
			if _, owned := compositionKept[n.emitted]; owned {
				continue
			}
			names = append(names, n.emitted)
		}
		if len(names) > 0 {
			partStore := NewVerdictStore(a.queries, a.runner, a.logger, VerdictModels{Gate: a.config.ResolvedLexicalGateLlm().Model, Fold: a.config.ResolvedAdjudicatorLlm().Model}, tags.PromotedGuardKeys(dbNames))
			var derr error
			dimensionVerdicts, derr = partStore.Parts(ctx, names, docId, reqID)
			if derr != nil {
				return nil, nil, derr
			}
		}
	}
	// a composition-owned name gets its marker before anything else, so a stray reply value can never make
	// it into the stamp; an absent or abstained parts verdict is not a false answer: it defers instead of
	// fabricating a failing signal the model never produced
	stampDimension := func(r *analyzer.TagQualityResult, name string) {
		if _, owned := compositionKept[name]; owned {
			r.CompositionKept = true
			return
		}
		v, ok := dimensionVerdicts[name]
		dimension, abstain := PartDimensionFeature(v, ok)
		if abstain {
			r.Defer = true
			return
		}
		r.Dimension = dimension
	}

	if len(uncached) > 0 {
		if !a.runner.HasTagQualityJudge() {
			a.logger.Error(reqID, "tagquality[%s]: judge not configured, keeping %d novel tags (born provisional)", analyzer.TagQualityVersion, len(uncached))
			for _, n := range uncached {
				decided[n.emitted] = tags.AdmissionDecision{Outcome: tags.AdmissionDefer, Reason: reasonJudgeUnavailable}
			}
		} else {
			model := a.config.ResolvedQualityLlm().Model
			for start := 0; start < len(uncached); start += qualityBatchSize {
				end := min(start+qualityBatchSize, len(uncached))
				batch := uncached[start:end]
				candidates := make([]analyzer.TagQualityCandidate, len(batch))
				for i, n := range batch {
					candidates[i] = analyzer.TagQualityCandidate{
						Index:    i,
						Term:     n.emitted,
						Category: n.promptCategory(),
					}
				}
				results, err := a.runner.JudgeTagQuality(ctx, reducedText, candidates)
				if err == nil && len(results) != len(batch) {
					err = fmt.Errorf("judge returned %d verdicts for %d candidates", len(results), len(batch))
				}
				if err != nil {
					var incomplete *analyzer.IncompleteReplyError
					switch {
					case errors.As(err, &incomplete):
						missing := incomplete.MissingSet()
						var deferred []string
						salvaged := 0
						for i := range batch {
							n := batch[i]
							if missing[i] {
								decided[n.emitted] = tags.AdmissionDecision{Outcome: tags.AdmissionDefer, Reason: reasonJudgeUnavailable}
								deferred = append(deferred, n.emitted)
								continue
							}
							salvaged++
							judgeDefer := results[i].Defer
							stampDimension(&results[i], n.emitted)
							decision := a.decideQuality(ctx, docId, n, results[i], judgeDefer, model, reqID)
							if decision.Outcome == tags.AdmissionReject {
								rejected[n.emitted] = true
								continue
							}
							decided[n.emitted] = decision
						}
						a.logger.Warn(reqID, "tagquality[%s]: partial judge reply, salvaged %d of %d candidates and deferred %q (born provisional): %v",
							analyzer.TagQualityVersion, salvaged, len(batch), deferred, err)
					case isCreditError(err):
						return nil, nil, err
					default:
						names := make([]string, len(batch))
						for i, n := range batch {
							names[i] = n.emitted
						}
						a.logger.Warn(reqID, "tagquality[%s]: judge failed for %q, keeping them (born provisional): %v",
							analyzer.TagQualityVersion, names, err)
						for _, n := range batch {
							decided[n.emitted] = tags.AdmissionDecision{Outcome: tags.AdmissionDefer, Reason: reasonJudgeUnavailable}
						}
					}
					continue
				}
				for i := range results {
					n := batch[i]
					judgeDefer := results[i].Defer
					stampDimension(&results[i], n.emitted)
					decision := a.decideQuality(ctx, docId, n, results[i], judgeDefer, model, reqID)
					if decision.Outcome == tags.AdmissionReject {
						rejected[n.emitted] = true
						continue
					}
					decided[n.emitted] = decision
				}
			}
		}
	}

	out := make([]string, 0, len(analysis.Tags))
	for _, tag := range analysis.Tags {
		if rejected[tag] {
			continue
		}
		out = append(out, tag)
	}
	return out, decided, nil
}

// writeTagQualityEvent records a verdict row for this document. A fresh
// verdict (model != "") writes the judged row; on conflict the row cached by
// another worker wins for this document's decision, followed by a
// cache-applied row with a NULL model, mirroring writeVerdictEvent.
func (a *Adjudicator) writeTagQualityEvent(ctx context.Context, docId int64, name string, criteria json.RawMessage, pass bool, outcome string, model string, reqID string) (bool, json.RawMessage, string) {
	verdictModel := sql.NullString{String: model, Valid: model != ""}
	n, err := a.queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docId,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      criteria,
		Pass:          pass,
		Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
		VerdictModel:  verdictModel,
		PolicyVersion: analyzer.TagQualityVersion,
	})
	if err != nil {
		a.logger.Error(reqID, "tag quality event insert failed: %v", err)
		return pass, criteria, model
	}
	if n > 0 || !verdictModel.Valid {
		return pass, criteria, model
	}

	rows, err := a.queries.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: analyzer.TagQualityVersion,
		TagNames:      []string{name},
	})
	if err != nil {
		a.logger.Error(reqID, "tag quality cache re-read after conflict failed: %v", err)
		return pass, criteria, model
	}
	if len(rows) == 0 {
		return pass, criteria, model
	}
	row := rows[0]
	if _, err := a.queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docId,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      row.Criteria,
		Pass:          row.Pass,
		Outcome:       row.Outcome,
		VerdictModel:  sql.NullString{},
		PolicyVersion: analyzer.TagQualityVersion,
	}); err != nil {
		a.logger.Error(reqID, "tag quality event insert failed: %v", err)
	}
	if row.VerdictModel.Valid {
		model = row.VerdictModel.String
	}
	return row.Pass, row.Criteria, model
}
