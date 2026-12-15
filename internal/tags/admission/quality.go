package admission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/tools"
)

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
		decision := tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: tags.ReasonKBNotSubject}
		a.logAdmission(reqID, n.emitted, "judge", decision, marshalTagQualityCriteria(r), model)
		return decision
	}
	outcome := tags.DecideAdmission(JudgeFeatures(r, n.features()))
	pass, criteria, finalModel := a.writeTagQualityEvent(ctx, docId, n.emitted, marshalTagQualityCriteria(r), outcome.Outcome == tags.AdmissionAdmit, outcome.Outcome.String(), model, true, reqID)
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
	Decisions       []tags.PolicyDecision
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
				decision := tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: tags.ReasonKBNotSubject}
				a.logAdmission(reqID, n.emitted, "cache", decision, row.Criteria, row.VerdictModel.String)
				rejected[n.emitted] = true
				continue
			}
			decision := DecisionFromStored(row.Criteria, row.Pass, n.features())
			a.writeTagQualityEvent(ctx, docId, n.emitted, row.Criteria, row.Pass, row.Outcome.String, row.VerdictModel.String, false, reqID)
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
			partStore := NewVerdictStore(a.queries, a.runner, a.logger, VerdictModels{Gate: a.runner.TagLexicalGateModel(), Fold: a.runner.TagAdjudicatorModel()}, tags.PromotedGuardKeys(dbNames))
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
			model := a.runner.TagQualityJudgeModel()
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

// writeTagQualityEvent records a verdict row for this document: a fresh judged verdict (fresh true) writes
// the judged row, and on conflict the row cached by another worker wins for this document's decision,
// followed by a cache-applied row (fresh false) carrying the winner's model; a cache hit also journals a
// cache-applied row with the cached verdict's model. An empty model on a decided write is rejected with an
// error log, and the decision still stands on the caller's values.
func (a *Adjudicator) writeTagQualityEvent(ctx context.Context, docId int64, name string, criteria json.RawMessage, pass bool, outcome string, model string, fresh bool, reqID string) (bool, json.RawMessage, string) {
	verdictModel, ok := tags.VerdictModelColumn(a.logger, reqID, "tag "+name, model)
	if !ok {
		return pass, criteria, model
	}
	n, err := a.queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docId,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      criteria,
		Pass:          pass,
		Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
		VerdictModel:  verdictModel,
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         fresh,
	})
	if err != nil {
		a.logger.Error(reqID, "tag quality event insert failed: %v", err)
		return pass, criteria, model
	}
	if n > 0 || !fresh {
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
	copyModel := row.VerdictModel.String
	if copyModel == "" {
		copyModel = model
	}
	copyCell, copyOK := tags.VerdictModelColumn(a.logger, reqID, "tag "+name, copyModel)
	if copyOK {
		if _, err := a.queries.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docId,
			TagName:       textnorm.NormalizeTag(name),
			Criteria:      row.Criteria,
			Pass:          row.Pass,
			Outcome:       row.Outcome,
			VerdictModel:  copyCell,
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         false,
		}); err != nil {
			a.logger.Error(reqID, "tag quality event insert failed: %v", err)
		}
	}
	if row.VerdictModel.Valid && row.VerdictModel.String != "" {
		model = row.VerdictModel.String
	}
	return row.Pass, row.Criteria, model
}
