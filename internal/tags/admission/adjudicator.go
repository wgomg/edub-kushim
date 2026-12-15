// Package admission is the tag admission machinery the enricher delegates to: decomposition decisions
// on compound tags, pinned-policy verdicts on pair matches, quality judging of novel tags, and identity
// resolution of candidate names against the store. It returns decisions to the caller; its own writes
// are the verdict and quality event rows it journals, plus the identity resolver's alias applications
// through its tag store. The rules it enforces are pinned in the tags package; the flows are documented in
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

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/kb"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tools"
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
)

// Adjudicator is the document-level admission machinery: it decomposes compound tags, journals pair
// verdicts, and judges the quality of novel tags. The enricher holds one and delegates the corresponding
// flow steps.
type Adjudicator struct {
	logger  *log.Logger
	queries *database.Queries
	runner  *tools.Runner
	kb      *kb.Store
}

// NewAdjudicator wires the machinery. When the LLM adjudicator or the quality judge is not configured,
// the corresponding steps degrade: conjunction splits fall back to the plain grammar split and novel
// tags stay, born provisional. The runner owns the judging models, so verdict rows record the model of
// the judge that actually answered rather than re-reading config. A nil knowledge base store disables
// the KB nomination and containment channels without touching any other step.
func NewAdjudicator(logger *log.Logger, queries *database.Queries, runner *tools.Runner, store *kb.Store) *Adjudicator {
	return &Adjudicator{
		logger:  logger,
		queries: queries,
		runner:  runner,
		kb:      store,
	}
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
	expander := tags.NewRuleExpansion(a.queries, a.logger, analyzer.TagSplitVersion)
	if len(names) > 0 {
		expanded, err := expander.Expand(ctx, names, reqID)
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
		expanded, err = expander.ExpandDerived(ctx, expanded, alongsideByCompound, rows, reqID)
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
	expanded, err := expander.ExpandDerived(ctx, expandCandidates(names, components, dropped), alongsideByCompound, rows, reqID)
	if err != nil {
		return nil, nil, nil, err
	}
	return withAlongside(expanded, alongsideByCompound), rows, alongsideByCompound, nil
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
