package admission

import (
	"context"
	"errors"
	"fmt"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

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

// JudgeCompounds is the compound judgment the emission gate's DecomposeTags and the stored-compound sweep
// share, so a candidate disposes identically on either path. It returns one criterion-versioned row per
// candidate, in order: a split row's parts are its components, a keep row's are the parts applied alongside.
// The rows carry no document — docId stamps only the fresh verdict rows the judgment writes (0 is the
// sweep's document-less provenance) — and the emission path stamps each returned row's own document. The
// parts test reads the substrate's reconstructibility over each judged cover; a compound the store does not
// hold has no extension, so the prospective ladder's promoted-parts proxy answers for it.
func (a *Adjudicator) JudgeCompounds(ctx context.Context, candidates []string, liveNames map[string]struct{}, promotedNames map[string]string, filter *analyzer.TagFilter, docId int64, reqID string) ([]tags.CompositionRow, error) {
	store := NewVerdictStore(a.queries, a.runner, a.logger, VerdictModels{Gate: a.runner.TagLexicalGateModel(), Fold: a.runner.TagAdjudicatorModel()}, tags.PromotedKeys(promotedNames))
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
	arbiterModel := a.runner.TagAdjudicatorModel()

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
				row.Model = cv.Model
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
			row.Model = cv.Model
			a.logger.Info(reqID, "tag split[%s]: drop %q (reason=%s)", analyzer.TagSplitVersion, candidate, row.Reason)
		default:
			row.Disposition = tags.CompositionKeep
			row.Reason = decision.Reason
			row.Model = cv.Model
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
// joint-tag grammar (fold-resolved and validated like a judged split) and records the deterministic marker;
// every other compound keeps whole under judge_unavailable, an undecided pending class that carries no model
// until a judge answers. It persists nothing and writes only composition rows.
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
		row.Model = "deterministic"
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

// RuledParts returns each ruled name's recorded operator split parts, keyed by the store's name recipe and
// expanded to a fixpoint so a chained rule resolves fully. Names without a rule are absent from the result,
// and a non-nil error is returned only when a rule lookup fails. It is the post-identity guard's entry
// point, which must apply the split gate's rules to the names identity resolved; passing every candidate
// name in one call resolves chains shared between names with a single set of rule lookups.
func (a *Adjudicator) RuledParts(ctx context.Context, names []string, reqID string) (map[string][]string, error) {
	return tags.NewRuleExpansion(a.queries, a.logger, analyzer.TagSplitVersion).RuledParts(ctx, names, reqID)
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

// splitSource names a split decision's verdict source and the model that judged it: a cached stored verdict
// carries the model its row was judged under, exactly as a fresh judge call carries its own, so the
// composition row records the verdict's provenance either way. The stored-compound sweep reads the same
// source the emission gate does.
func splitSource(cv CompoundVerdict) (reason, model string) {
	if cv.Cached {
		return tags.CompositionReasonCached, cv.Model
	}
	return tags.CompositionReasonJudge, cv.Model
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

// bandPair carries the verdict provenance a stored pair row needs: the verdict's producer — the judge model
// or the deterministic marker — and whether it came from the cache.
type bandPair struct {
	verdict types.TagVerdict
	model   string
	cached  bool
}

func (a *Adjudicator) writeVerdictEvent(ctx context.Context, docId int64, d tags.PolicyDecision, bp *bandPair, reqID string) {
	what := fmt.Sprintf("%q -> %q", d.Query, d.Target)
	verdictModel, ok := tags.VerdictModelColumn(a.logger, reqID, what, bp.model)
	if !ok {
		return
	}
	n, err := a.queries.InsertTagVerdictEvent(ctx, database.InsertTagVerdictEventParams{
		DocumentID:    docId,
		Query:         textnorm.NormalizeTag(d.Query),
		Target:        textnorm.NormalizeTag(d.Target),
		Sim:           d.Sim,
		Verdict:       bp.verdict,
		VerdictModel:  verdictModel,
		PolicyVersion: tags.PolicyVersion,
		Fresh:         !bp.cached,
	})
	if err != nil {
		a.logger.Error(reqID, "tag verdict event insert failed: %v", err)
		return
	}
	if n > 0 || bp.cached {
		return
	}

	rows, err := a.queries.LatestTagVerdictsForPairs(ctx, database.LatestTagVerdictsForPairsParams{
		PolicyVersion: tags.PolicyVersion,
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
	if rows[0].VerdictModel.Valid && rows[0].VerdictModel.String != "" {
		bp.model = rows[0].VerdictModel.String
	}
	copyCell, copyOK := tags.VerdictModelColumn(a.logger, reqID, what, bp.model)
	if !copyOK {
		return
	}
	if _, err := a.queries.InsertTagVerdictEvent(ctx, database.InsertTagVerdictEventParams{
		DocumentID:    docId,
		Query:         textnorm.NormalizeTag(d.Query),
		Target:        textnorm.NormalizeTag(d.Target),
		Sim:           d.Sim,
		Verdict:       bp.verdict,
		VerdictModel:  copyCell,
		PolicyVersion: tags.PolicyVersion,
		Fresh:         false,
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
