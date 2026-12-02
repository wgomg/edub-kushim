package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
	"github.com/wgomg/edub-kushim/internal/types"
)

type provisionalEntry struct {
	id         int64
	name       string
	docs       int64
	acceptedAt time.Time
	demoted    bool
}

// sweepPromoteReason maps a provisional row's demotion state and its decision reason to the audit reason
// the promotion records. An operator acceptance outranks the re-promotion path, so an accepted row keeps
// the operator standing its waiver grants.
func sweepPromoteReason(demoted bool, decisionReason string) string {
	if decisionReason == tags.ReasonOperatorAccept {
		return tags.PromoteReasonSweepAccepted
	}
	if demoted {
		return tags.PromoteReasonSweepRepromote
	}
	return tags.PromoteReasonSweep
}

// notifyKept records one operator decision the current criteria disagree with: the caller's tally and one
// named report entry. The value keeps its standing; only an operator changes it.
func notifyKept(report *Report, tally *int, name, reason string) {
	*tally++
	report.Notified = append(report.Notified, DemotionEntry{Name: name, Reason: reason})
}

// provisionalOutcome applies one provisional tag's decision: an admitted
// decision at or above the live-mass floor promotes; a reject or defer
// logs once and stays for review; an admit below the floor stays a silent
// pending candidate.
func (r *Reconciler) provisionalOutcome(name string, decision tags.AdmissionDecision, docs int64, floor int64) (promote, deferred bool) {
	if tags.DecidePromotion(decision.Outcome, docs, floor) {
		return true, false
	}
	if decision.Outcome != tags.AdmissionAdmit {
		r.logger.Info("", "tag reconcile: provisional tag %q left for review (outcome=%s reason=%s)", name, decision.Outcome, decision.Reason)
		return false, true
	}
	return false, false
}

func (r *Reconciler) sweepProvisionalTags(ctx context.Context, cfg *config.Config, report *Report) {
	graceDays := cfg.Enricher.TagReconcile.ProvisionalGraceDays
	floor := int64(cfg.Enricher.TagReconcile.RecurrenceFloor)
	cutoff := time.Now().Add(-time.Duration(graceDays) * 24 * time.Hour)

	worklist, err := r.client.ListProvisionalTagsOlderThan(ctx, database.ListProvisionalTagsOlderThanParams{
		OperatorReason: tags.DemotionOperator,
		Cutoff:         cutoff,
	})
	if err != nil {
		r.logger.Error("", "tag reconcile: list provisional tags: %v", err)
		return
	}
	report.Provisional.Worklist = len(worklist)
	if len(worklist) == 0 {
		return
	}

	ids := make([]int64, len(worklist))
	names := make([]string, len(worklist))
	for i, t := range worklist {
		ids[i] = t.ID
		names[i] = t.Name
	}
	held, err := tags.IdentityHeldNamesAnyVersion(ctx, r.client.Queries, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: provisional identity hold lookup: %v", err)
		return
	}
	compositionHeld, err := tags.CompositionHeldNames(ctx, r.client.Queries, names, analyzer.TagSplitVersion)
	if err != nil {
		r.logger.Error("", "tag reconcile: provisional composition hold lookup: %v", err)
		return
	}
	assigned, err := r.client.CountTagDocumentsByTagIDs(ctx, ids)
	if err != nil {
		r.logger.Error("", "tag reconcile: count provisional tag documents: %v", err)
		return
	}
	assignedCounts := make(map[int64]int64, len(assigned))
	for _, row := range assigned {
		assignedCounts[row.TagID] = row.DocumentCount
	}

	// promotion evidence is live-document only, like the judge's text input
	liveCounts, err := tags.NewStore(r.client.Queries).LiveMass(ctx, ids)
	if err != nil {
		r.logger.Error("", "tag reconcile: count live provisional tag documents: %v", err)
		return
	}

	events, err := r.tag.LatestQualityEventsForNames(ctx, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: provisional tag verdict lookup: %v", err)
		return
	}
	verdicts := make(map[string]database.LatestTagQualityEventsForNamesRow, len(events))
	for _, e := range events {
		verdicts[e.TagName] = e
	}

	var rejudge []*provisionalEntry
	for _, t := range worklist {
		if assignedCounts[t.ID] == 0 {
			// the orphan sweep in this same run owns rows without a live assignment; a trashed-only row still
			// owes a rejudge and skips there
			report.Provisional.ZeroAssign++
			continue
		}
		if hold, ok := held[t.Name]; ok {
			report.Provisional.Skipped++
			r.logger.Info("", "tag reconcile: identity hold %q (anchor=%q) — left for review", t.Name, hold.Anchor)
			continue
		}
		if reason, ok := compositionHeld[t.Name]; ok {
			report.Provisional.Skipped++
			r.logger.Info("", "tag reconcile: composition hold %q (reason=%s) — left for review", t.Name, reason)
			continue
		}
		docs := liveCounts[t.ID]

		row, ok := verdicts[t.Name]
		if !ok {
			rejudge = append(rejudge, &provisionalEntry{
				id: t.ID, name: t.Name, docs: docs,
				acceptedAt: t.AcceptedAt.Time, demoted: t.DemotedAt.Valid,
			})
			continue
		}
		decision := admission.DecisionFromStored(row.Criteria, row.Pass, tags.AdmissionFeatures{})
		decision = tags.WithAcceptance(decision, t.AcceptedAt.Time)
		if promote, deferred := r.provisionalOutcome(t.Name, decision, docs, floor); !promote {
			if deferred && t.AcceptedAt.Valid {
				notifyKept(report, &report.Provisional.Notified, t.Name, decision.Reason)
				r.logger.Info("", "tag reconcile: accepted tag %q disagrees with current criteria (reason=%s) — kept for review",
					t.Name, decision.Reason)
			}
			continue
		}

		if report.ReportOnly {
			report.Provisional.Promoted++
			verb := "promote"
			if t.DemotedAt.Valid {
				report.Provisional.Repromoted++
				verb = "re-promote"
			}
			r.logger.Info("", "tag reconcile (report-only): would %s %q (docs=%d model=%s rule_set=decision-%s floor=%d)",
				verb, t.Name, docs, verdictModelLabel(row.VerdictModel), tags.DecisionRuleSetVersion, floor)
			continue
		}
		promoteReason := sweepPromoteReason(t.DemotedAt.Valid, decision.Reason)
		if _, status, err := r.tag.Promote(ctx, t.ID, promoteReason); err != nil {
			r.logger.Error("", "tag reconcile: promote provisional tag %q: %v", t.Name, err)
		} else if status == types.PromotePromoted {
			report.Provisional.Promoted++
			verb := "promoted"
			if t.DemotedAt.Valid {
				report.Provisional.Repromoted++
				verb = "re-promoted"
			}
			r.logger.Info("", "tag reconcile: %s %q (docs=%d model=%s rule_set=decision-%s floor=%d)",
				verb, t.Name, docs, verdictModelLabel(row.VerdictModel), tags.DecisionRuleSetVersion, floor)
		}
	}

	if len(rejudge) == 0 {
		return
	}

	budget := cfg.Enricher.TagReconcile.MaxRejudge
	if len(rejudge) > budget {
		rejudge = rejudge[:budget]
	}

	if report.ReportOnly {
		report.Provisional.Rejudged = len(rejudge)
		r.logger.Info("", "tag reconcile (report-only): would re-judge %d provisional tags older than %d days", len(rejudge), graceDays)
		return
	}
	if !cfg.Enricher.TagQuality.Enabled || !r.runner.HasTagQualityJudge() {
		report.Provisional.NoJudge = len(rejudge)
		r.logger.Info("", "tag reconcile: tag quality judge is not configured — %d provisional tags stay queued", len(rejudge))
		return
	}

	r.rejudgeProvisionalTags(ctx, cfg, rejudge, report)
}

// errNoJudgeText marks a stored name with no live document text, which callers count as skipped, not failed.
var errNoJudgeText = errors.New("no live document text")

// rejudgeStoredName decides one stored name afresh under the current criteria from its first live document
// and records the verdict, so the provisional sweep, the demotion arm, and the operator's re-judge judge
// identically. A compound whose latest composition row decided to keep it whole is stamped composition-owned
// instead: the composition gate already answered the dimension question, so the parts store is never built
// or read for it. A name with no live document text yields errNoJudgeText, and any other failure is returned
// for the caller to count.
func (r *Reconciler) rejudgeStoredName(ctx context.Context, cfg *config.Config, tagID int64, name string) (tags.AdmissionDecision, string, error) {
	docID, err := r.client.FirstDocumentIDForTag(ctx, tagID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			r.logger.Info("", "tag reconcile: tag %q has no live document — left for review", name)
			return tags.AdmissionDecision{}, "", errNoJudgeText
		}
		return tags.AdmissionDecision{}, "", err
	}
	doc, err := r.client.GetDocumentTextForTagQuality(ctx, docID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			r.logger.Info("", "tag reconcile: tag %q has no live document text — left for review", name)
			return tags.AdmissionDecision{}, "", errNoJudgeText
		}
		return tags.AdmissionDecision{}, "", err
	}

	reduced, err := r.runner.ReduceContent(ctx, doc.TextContent.String,
		matcher.TargetWordCount(int(doc.WordCount), cfg.Enricher.TagMatcher.ReduceTargetWords))
	if err != nil {
		r.logger.Error("", "tag reconcile: reduce text for tag %q: %v", name, err)
	}

	// a unit is never a compound, so a single word's journal read returns nothing; the state read is one
	// indexed lookup and a failure never spends the judge call
	states, err := tags.CompositionStatesForNames(ctx, r.client.Queries, []string{name}, analyzer.TagSplitVersion)
	if err != nil {
		return tags.AdmissionDecision{}, "", err
	}
	state := states[tags.StoredName(name)]
	compositionOwned := tags.DecidedCompositionKeep(state.Disposition, state.Reason)

	candidates := []analyzer.TagQualityCandidate{{
		Index:    0,
		Term:     name,
		Category: analyzer.TagCategoryOther,
	}}
	results, err := r.runner.JudgeTagQuality(ctx, reduced.Text, candidates)
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		results, err = r.runner.JudgeTagQuality(ctx, reduced.Text, candidates)
	}
	if err != nil {
		return tags.AdmissionDecision{}, "", err
	}
	if len(results) != len(candidates) {
		return tags.AdmissionDecision{}, "", fmt.Errorf("judge returned %d verdicts for %q", len(results), name)
	}

	res := results[0]
	if compositionOwned {
		// the composition gate keeps the compound whole and owns the dimension question: the parts verdict is
		// neither read nor merged into the judge's abstention, exactly as the emission gate stamps it
		res.CompositionKept = true
	} else {
		// the parts pass owns the dimension question: resolve its verdict for this name and stamp it, so a
		// re-judged name is not decided on a fabricated false dimension; an absent or abstained verdict defers
		partStore := admission.NewVerdictStore(r.client.Queries, r.runner, r.logger, admission.VerdictModels{Gate: cfg.ResolvedLexicalGateLlm().Model, Fold: cfg.ResolvedAdjudicatorLlm().Model}, nil)
		dimension, abstain, verr := partStore.DimensionFeature(ctx, name, docID, "")
		if verr != nil {
			return tags.AdmissionDecision{}, "", verr
		}
		if abstain {
			res.Defer = true
		} else {
			res.Dimension = dimension
		}
	}
	criteria, err := json.Marshal(res.Criteria())
	if err != nil {
		return tags.AdmissionDecision{}, "", err
	}
	decision := tags.DecideAdmission(admission.JudgeFeatures(res, tags.AdmissionFeatures{}))
	model := cfg.ResolvedQualityLlm().Model
	storedCriteria, pass, finalModel, err := r.recordProvisionalVerdict(ctx, docID, name, criteria, decision.Outcome == tags.AdmissionAdmit, decision.Outcome.String(), model)
	if err != nil {
		return tags.AdmissionDecision{}, "", err
	}
	decision = admission.DecisionFromStored(storedCriteria, pass, tags.AdmissionFeatures{})
	return decision, finalModel, nil
}

func (r *Reconciler) rejudgeProvisionalTags(ctx context.Context, cfg *config.Config, entries []*provisionalEntry, report *Report) {
	floor := int64(cfg.Enricher.TagReconcile.RecurrenceFloor)
	for _, e := range entries {
		decision, finalModel, err := r.rejudgeStoredName(ctx, cfg, e.id, e.name)
		if err != nil {
			if errors.Is(err, errNoJudgeText) {
				report.Provisional.Skipped++
				continue
			}
			r.logger.Warn("", "tag reconcile: judge provisional tag %q: %v", e.name, err)
			report.Provisional.Failed++
			continue
		}
		report.Provisional.Rejudged++

		decision = tags.WithAcceptance(decision, e.acceptedAt)
		if promote, deferred := r.provisionalOutcome(e.name, decision, e.docs, floor); !promote {
			if deferred {
				if e.acceptedAt.IsZero() {
					report.Provisional.Deferred++
				} else {
					notifyKept(report, &report.Provisional.Notified, e.name, decision.Reason)
					r.logger.Info("", "tag reconcile: accepted tag %q disagrees with current criteria (reason=%s) — kept for review",
						e.name, decision.Reason)
				}
			}
			continue
		}
		promoteReason := sweepPromoteReason(e.demoted, decision.Reason)
		if _, status, err := r.tag.Promote(ctx, e.id, promoteReason); err != nil {
			r.logger.Error("", "tag reconcile: promote provisional tag %q: %v", e.name, err)
		} else if status == types.PromotePromoted {
			report.Provisional.Promoted++
			verb := "promoted"
			if e.demoted {
				report.Provisional.Repromoted++
				verb = "re-promoted"
			}
			r.logger.Info("", "tag reconcile: %s %q (docs=%d model=%s rule_set=decision-%s floor=%d)",
				verb, e.name, e.docs, finalModel, tags.DecisionRuleSetVersion, floor)
		}
	}
}
