package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/kb"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

func (r *Reconciler) sweepOrphanTags(ctx context.Context, cfg *config.Config, report *Report) {
	graceDays := cfg.Enricher.TagReconcile.DeadTagGraceDays
	cutoff := time.Now().Add(-time.Duration(graceDays) * 24 * time.Hour)

	q := r.client.Queries
	if report.ReportOnly {
		// refresh marks in a rolled-back transaction so the report predicts
		// the next apply on the same state without persisting anything
		tx, err := r.client.BeginTx(ctx, nil)
		if err != nil {
			r.logger.Error("", "tag reconcile: begin orphan mark transaction: %v", err)
			return
		}
		defer tx.Rollback()
		q = r.client.WithTx(tx)
	}

	if _, err := q.ClearOrphanTagMarks(ctx); err != nil {
		r.logger.Error("", "tag reconcile: clear orphan tag marks: %v", err)
		return
	}
	if _, err := q.MarkOrphanTags(ctx); err != nil {
		r.logger.Error("", "tag reconcile: mark orphan tags: %v", err)
		return
	}

	planned, err := q.ListOrphanTags(ctx, cutoff)
	if err != nil {
		r.logger.Error("", "tag reconcile: list orphan tags: %v", err)
		return
	}
	if len(planned) == 0 {
		return
	}

	if report.ReportOnly {
		report.Swept = len(planned)
		r.logger.Info("", "tag reconcile (report-only): would delete %d tags orphaned for over %d days%s",
			len(planned), graceDays, sampleNamesSuffix(planned))
		return
	}

	deleted, err := q.DeleteOrphanTags(ctx, cutoff)
	if err != nil {
		r.logger.Error("", "tag reconcile: delete orphan tags: %v", err)
		return
	}
	report.Swept = len(deleted)
	if err := r.tag.RemoveFromStore(ctx, deleted); err != nil {
		r.logger.Error("", "tag reconcile: remove swept tags from store: %v", err)
	}
	r.logger.Info("", "tag reconcile: deleted %d tags orphaned for over %d days%s",
		len(deleted), graceDays, sampleNamesSuffix(deleted))
}

func sampleNamesSuffix(names []string) string {
	const maxSample = 5
	if len(names) > maxSample {
		return fmt.Sprintf(": %s, …", strings.Join(names[:maxSample], ", "))
	}
	return ": " + strings.Join(names, ", ")
}

type retentionEntry struct {
	id     int64
	name   string
	reason string
}

// sweepRetentionTags removes stored rows the current rules have decided are not values: a decided drop
// under the current split criteria, or a reject under the current quality criteria, once the decision has
// stood for the retention window. Seeded values, identity-held names (review owns the hold), alias targets
// and rows with an empty live extension stay — the orphan sweep in this same run owns the last, and a
// promoted decided drop demotes through the demotion arm first. Nothing is written to the deleted-tag
// blocklist: a removed name re-proposed after the sweep is suppressed by the versioned verdict cache until
// a criteria bump re-opens judgment (docs/specs/tags/definition.md §6.4).
func (r *Reconciler) sweepRetentionTags(ctx context.Context, cfg *config.Config, report *Report) {
	windowDays := cfg.Enricher.TagReconcile.RetentionDays
	cutoff := time.Now().Add(-time.Duration(windowDays) * 24 * time.Hour)

	worklist, err := r.client.ListRetentionCandidates(ctx, cutoff)
	if err != nil {
		r.logger.Error("", "tag reconcile: list retention candidates: %v", err)
		return
	}
	report.Retention.Worklist = len(worklist)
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
		r.logger.Error("", "tag reconcile: retention identity hold lookup: %v", err)
		return
	}
	compositionHeld, states, err := tags.CompositionReview(ctx, r.client.Queries, names, analyzer.TagSplitVersion)
	if err != nil {
		r.logger.Error("", "tag reconcile: retention composition lookup: %v", err)
		return
	}
	events, err := r.tag.LatestQualityEventsForNames(ctx, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: retention verdict lookup: %v", err)
		return
	}
	verdicts := make(map[string]database.LatestTagQualityEventsForNamesRow, len(events))
	for _, e := range events {
		verdicts[e.TagName] = e
	}
	liveCounts, err := tags.NewStore(r.client.Queries).LiveMass(ctx, ids)
	if err != nil {
		r.logger.Error("", "tag reconcile: retention live mass lookup: %v", err)
		return
	}

	var planned []retentionEntry
	for _, t := range worklist {
		key := tags.StoredName(t.Name)

		state := states[key]
		drop := state.Decided && state.Disposition == tags.CompositionDrop
		reject := false
		var decidedAt time.Time
		reason := ""
		if drop {
			decidedAt = state.DecidedAt
			reason = compositionHeld[key]
		}
		if row, ok := verdicts[t.Name]; ok {
			decision := admission.DecisionFromStored(row.Criteria, row.Pass, tags.AdmissionFeatures{})
			if decision.Outcome == tags.AdmissionReject {
				reject = true
				if decidedAt.IsZero() || row.FirstVerdictAt.Before(decidedAt) {
					decidedAt = row.FirstVerdictAt
					reason = decision.Reason
				}
			}
		}
		if !drop && !reject {
			continue
		}

		_, identityHeld := held[t.Name]
		features := tags.RetentionFeatures{
			DecidedDrop:   drop,
			RejectStamped: reject,
			IdentityHeld:  identityHeld,
			LiveMassZero:  liveCounts[t.ID] == 0,
			DecisionOld:   !decidedAt.After(cutoff),
		}
		if tags.DecideRetention(features) {
			planned = append(planned, retentionEntry{id: t.ID, name: t.Name, reason: reason})
			continue
		}
		switch {
		case features.IdentityHeld:
			report.Retention.Held++
		case features.LiveMassZero:
			report.Retention.ZeroLive++
		}
	}

	budget := cfg.Enricher.TagReconcile.MaxRejudge
	if len(planned) > budget {
		report.Capped += len(planned) - budget
		planned = planned[:budget]
	}
	if len(planned) == 0 {
		return
	}

	if report.ReportOnly {
		report.Retention.Removed = len(planned)
		names := make([]string, len(planned))
		for i, e := range planned {
			report.PlannedRemovals = append(report.PlannedRemovals, RetentionEntry{Name: e.name, Reason: e.reason})
			names[i] = e.name
		}
		r.logger.Info("", "tag reconcile (report-only): would remove %d decided non-values past the %d-day retention window%s",
			len(planned), windowDays, sampleNamesSuffix(names))
		return
	}

	removeIDs := make([]int64, len(planned))
	reasons := make(map[string]string, len(planned))
	for i, e := range planned {
		removeIDs[i] = e.id
		reasons[e.name] = e.reason
	}
	deleted, err := r.client.DeleteRetentionTags(ctx, removeIDs)
	if err != nil {
		r.logger.Error("", "tag reconcile: delete retention tags: %v", err)
		report.Retention.Failed += len(removeIDs)
		return
	}
	report.Retention.Removed = len(deleted)
	for _, name := range deleted {
		report.Removed = append(report.Removed, RetentionEntry{Name: name, Reason: reasons[name]})
	}
	if err := r.tag.RemoveFromStore(ctx, deleted); err != nil {
		r.logger.Error("", "tag reconcile: remove retention tags from store: %v", err)
	}
	r.logger.Info("", "tag reconcile: removed %d decided non-values past the %d-day retention window (rule_set=decision-%s)%s",
		len(deleted), windowDays, tags.DecisionRuleSetVersion, sampleNamesSuffix(deleted))
}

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

// sweepPromotedTags withdraws the standing of values the current rules no longer back: their live mass fell
// below the configured recurrence floor, or a stale verdict re-judges to reject or defer. A value younger
// than the demotion grace keeps its standing instead of decaying. A current-version verdict is respected as
// it stands. Operator standing outranks the rules: a promoted value whose row records standing_source
// 'operator' is re-judged for evidence and notified on a disagreement, never demoted by the verdict — only
// mass decay still applies to it. Held names and judge failures stay promoted.
func (r *Reconciler) sweepPromotedTags(ctx context.Context, cfg *config.Config, report *Report) {
	floor := int64(cfg.Enricher.TagReconcile.RecurrenceFloor)
	graceDays := cfg.Enricher.TagReconcile.DemotionGraceDays
	cutoff := time.Now().Add(-graceWindow(graceDays))
	worklist, err := r.client.ListPromotedTagsForDemotion(ctx)
	if err != nil {
		r.logger.Error("", "tag reconcile: list promoted tags for demotion: %v", err)
		return
	}
	report.Demotion.Worklist = len(worklist)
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
		r.logger.Error("", "tag reconcile: demotion identity hold lookup: %v", err)
		return
	}
	compositionHeld, err := tags.CompositionHeldNames(ctx, r.client.Queries, names, analyzer.TagSplitVersion)
	if err != nil {
		r.logger.Error("", "tag reconcile: demotion composition hold lookup: %v", err)
		return
	}

	liveCounts, err := tags.NewStore(r.client.Queries).LiveMass(ctx, ids)
	if err != nil {
		r.logger.Error("", "tag reconcile: count promoted tag live documents: %v", err)
		return
	}

	events, err := r.tag.LatestQualityEventsForNames(ctx, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: promoted tag verdict lookup: %v", err)
		return
	}
	verdicts := make(map[string]database.LatestTagQualityEventsForNamesRow, len(events))
	for _, e := range events {
		verdicts[e.TagName] = e
	}

	var massDecay []database.ListPromotedTagsForDemotionRow
	var rejudge []database.ListPromotedTagsForDemotionRow
	for _, t := range worklist {
		if hold, ok := held[t.Name]; ok {
			report.Demotion.Held++
			r.logger.Info("", "tag reconcile: demotion identity hold %q (anchor=%q) — left for review", t.Name, hold.Anchor)
			continue
		}
		if reason, ok := compositionHeld[t.Name]; ok {
			report.Demotion.Held++
			r.logger.Info("", "tag reconcile: demotion composition hold %q (reason=%s) — left for review", t.Name, reason)
			continue
		}

		if tags.DecideMassDemotion(liveCounts[t.ID], floor) {
			if graceDays > 0 && (!t.CreatedAt.Valid || t.CreatedAt.Time.After(cutoff)) {
				report.Skips["demotion_grace"]++
				r.logger.Debug("", "tag reconcile: %q is younger than the demotion grace — left promoted", t.Name)
				continue
			}
			massDecay = append(massDecay, t)
			continue
		}

		if _, ok := verdicts[t.Name]; ok {
			// a current-version verdict: the value stands as decided; only live mass can still demote it
			continue
		}
		rejudge = append(rejudge, t)
	}

	// revocations and re-judgments draw on one per-run bound, so a bulk document purge cannot make a single
	// run fire an unbounded burst of store RPCs; whatever the bound defers stays on the worklist for the next run
	budget := cfg.Enricher.TagReconcile.MaxRejudge
	if len(massDecay) > budget {
		report.Capped += len(massDecay) - budget
		massDecay = massDecay[:budget]
	}
	for _, t := range massDecay {
		report.Demotion.MassDecay++
		r.demote(ctx, report, t.ID, t.Name, tags.DemotionMassDecay)
	}

	if len(rejudge) == 0 {
		return
	}

	remaining := max(budget-len(massDecay), 0)
	if len(rejudge) > remaining {
		report.Capped += len(rejudge) - remaining
		rejudge = rejudge[:remaining]
	}
	if len(rejudge) == 0 {
		return
	}

	if report.ReportOnly {
		report.Demotion.Rejudged = len(rejudge)
		r.logger.Info("", "tag reconcile (report-only): would re-judge %d promoted tags under the current criteria", len(rejudge))
		return
	}
	if !cfg.Enricher.TagQuality.Enabled || !r.runner.HasTagQualityJudge() {
		report.Demotion.NoJudge = len(rejudge)
		r.logger.Info("", "tag reconcile: tag quality judge is not configured — %d promoted tags keep their influence", len(rejudge))
		return
	}

	for _, t := range rejudge {
		decision, _, err := r.rejudgeStoredName(ctx, cfg, t.ID, t.Name)
		if err != nil {
			if errors.Is(err, errNoJudgeText) {
				report.Demotion.Skipped++
				continue
			}
			r.logger.Warn("", "tag reconcile: judge promoted tag %q: %v", t.Name, err)
			report.Demotion.Failed++
			continue
		}
		report.Demotion.Rejudged++
		if decision.Outcome == tags.AdmissionAdmit {
			continue
		}
		if t.StandingSource == tags.StandingOperator {
			notifyKept(report, &report.Demotion.Notified, t.Name, decision.Reason)
			r.logger.Info("", "tag reconcile: operator-standing %q disagrees with current criteria (reason=%s) — kept, notified",
				t.Name, decision.Reason)
			continue
		}
		r.demote(ctx, report, t.ID, t.Name, decision.Reason)
	}
}

func (r *Reconciler) demote(ctx context.Context, report *Report, id int64, name, reason string) {
	if report.ReportOnly {
		r.planDemotion(report, name, reason)
		return
	}
	r.applyDemotion(ctx, id, name, reason, report)
}

// planDemotion records one demotion a report-only run would apply, so the planned list, the tally, and the
// log line have a single owner instead of being repeated at each reporting call site.
func (r *Reconciler) planDemotion(report *Report, name, reason string) {
	report.Demotion.Demoted++
	report.PlannedDemotions = append(report.PlannedDemotions, DemotionEntry{Name: name, Reason: reason})
	r.logger.Info("", "tag reconcile (report-only): would demote %q (reason=%s rule_set=decision-%s)",
		name, reason, tags.DecisionRuleSetVersion)
}

func (r *Reconciler) recordProvisionalVerdict(ctx context.Context, docID int64, name string, criteria json.RawMessage, pass bool, outcome string, model string) (json.RawMessage, bool, string, error) {
	verdictModel := sql.NullString{String: model, Valid: model != ""}
	stored, err := r.client.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      criteria,
		Pass:          pass,
		Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
		VerdictModel:  verdictModel,
		PolicyVersion: analyzer.TagQualityVersion,
	})
	if err != nil {
		return nil, false, "", err
	}
	if stored > 0 || !verdictModel.Valid {
		return criteria, pass, model, nil
	}

	// another writer recorded a fresh verdict first — keep it, never overwrite
	rows, err := r.tag.LatestQualityEventsForNames(ctx, []string{name})
	if err != nil {
		return nil, false, "", err
	}
	if len(rows) == 0 {
		return criteria, pass, model, nil
	}
	return rows[0].Criteria, rows[0].Pass, verdictModelLabel(rows[0].VerdictModel), nil
}

func verdictModelLabel(model sql.NullString) string {
	if !model.Valid || model.String == "" {
		return "cached"
	}
	return model.String
}

// sweepTwins works the canonicalization worklist the measurement substrate proposes (extension-algebra D1).
// The rules dispose, never the measurement: a pinned variant class aliases to the PreferCanonical winner
// with no judge call, and the rest become pending same-intent evidence the run's own identity sweep settles,
// so a store-side pair is judged exactly as an emitted one. A loser aliases and is never deleted; held names
// stay for review. A failed hold, alias, settled, or mass lookup aborts the arm rather than disabling the
// gate, the pair list is bounded by MaxRejudge, and the alias documents by MaxRetag.
func (r *Reconciler) sweepTwins(ctx context.Context, cfg *config.Config, report *Report, pairKeys map[string]struct{}) {
	worklists, err := tags.NewStore(r.client.Queries).LatestWorklists(ctx)
	if err != nil {
		r.logger.Error("", "tag reconcile: load measurement worklists: %v", err)
		return
	}
	report.Measurement = &MeasurementRun{
		RunID:      worklists.RunID.String(),
		SnapshotAt: worklists.SnapshotAt,
		Absent:     worklists.Absent,
	}
	report.Twins.Worklist = len(worklists.Worklists.Twins)
	report.Worklist.Twins = report.Twins.Worklist
	report.Siblings = SiblingCounts{Worklist: len(worklists.Worklists.Siblings)}
	for _, sibling := range worklists.Worklists.Siblings {
		if sibling.Gray {
			report.Siblings.Gray++
		} else {
			report.Siblings.Firm++
		}
	}
	if worklists.Absent || len(worklists.Worklists.Twins) == 0 {
		return
	}

	twins := worklists.Worklists.Twins
	if len(twins) > cfg.Enricher.TagReconcile.MaxRejudge {
		report.Capped += len(twins) - cfg.Enricher.TagReconcile.MaxRejudge
		twins = twins[:cfg.Enricher.TagReconcile.MaxRejudge]
	}

	participantNames := make(map[string]struct{}, len(twins)*2)
	for _, twin := range twins {
		participantNames[twin.A] = struct{}{}
		participantNames[twin.B] = struct{}{}
	}
	names := make([]string, 0, len(participantNames))
	for name := range participantNames {
		names = append(names, name)
	}

	// the run's own splits and flips may have removed rows since the snapshot, so read the live names fresh
	allTags, err := r.tag.ListAll(ctx)
	if err != nil {
		r.logger.Error("", "tag reconcile: twins: list store names failed: %v", err)
		return
	}
	live := make(map[string]struct{}, len(allTags))
	tagID := make(map[string]int64, len(allTags))
	for _, t := range allTags {
		live[t.Name] = struct{}{}
		tagID[t.Name] = t.ID
	}

	// a failed lookup would silently disable the review gate in apply mode, so the arm aborts for the run
	// instead of degrading to empty safety state
	held, err := tags.IdentityHeldNamesAnyVersion(ctx, r.client.Queries, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: twins: identity hold lookup failed, arm skipped: %v", err)
		return
	}
	aliases, err := tags.ResolveAliases(ctx, r.client.Queries, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: twins: alias lookup failed, arm skipped: %v", err)
		return
	}
	settled, err := r.settledTwinPairs(ctx, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: twins: settled-pair lookup failed, arm skipped: %v", err)
		return
	}

	seen := make(map[string]struct{}, len(twins))
	var aliasActions []tags.AliasAction
	var pendingRows []tags.EvidenceRow
	for _, twin := range twins {
		a, b := twin.A, twin.B
		if _, ok := live[a]; !ok {
			report.Twins.Skipped++
			continue
		}
		if _, ok := live[b]; !ok {
			report.Twins.Skipped++
			continue
		}
		if _, ok := held[a]; ok {
			report.Twins.Held++
			continue
		}
		if _, ok := held[b]; ok {
			report.Twins.Held++
			continue
		}
		if textnorm.SplitJointTag(a) != nil || textnorm.SplitJointTag(b) != nil {
			report.Twins.Skipped++
			continue
		}
		if aliases[a] != "" || aliases[b] != "" {
			report.Twins.Skipped++
			continue
		}
		key := twinPairKey(a, b)
		if _, ok := settled[key]; ok {
			report.Twins.Settled++
			continue
		}
		if _, ok := pairKeys[key]; ok {
			report.Twins.Skipped++
			continue
		}
		if _, ok := seen[key]; ok {
			report.Twins.Skipped++
			continue
		}
		seen[key] = struct{}{}

		if tags.VariantClass(a, b) != "" {
			winner := tags.PreferCanonical(a, b)
			loser := a
			if winner == a {
				loser = b
			}
			if report.ReportOnly {
				report.PlannedAliases = append(report.PlannedAliases, PairEntry{Query: loser, Target: winner, Reason: "deterministic"})
				report.Twins.Planned++
				r.logger.Info("", "tag reconcile (report-only): would alias twin %q onto %q (deterministic variant)", loser, winner)
				continue
			}
			aliasActions = append(aliasActions, tags.AliasAction{AliasName: loser, Canonical: winner, RemoveExistingTag: true})
			continue
		}

		if report.ReportOnly {
			report.Twins.Pending++
			continue
		}
		pendingRows = append(pendingRows, tags.EvidenceRow{
			Kind:      tags.IdentityKindSameIntent,
			Candidate: a,
			Partner:   b,
		})
	}

	if len(aliasActions) > 0 {
		aliasActions = r.boundTwinAliases(ctx, cfg, aliasActions, tagID, report)
	}

	if len(aliasActions) > 0 {
		outcomes, err := r.tag.ApplyAliasPlan(ctx, aliasActions)
		if err != nil {
			r.logger.Error("", "tag reconcile: twins: alias plan failed for %d pairs: %v", len(aliasActions), err)
			for range aliasActions {
				report.Skips["alias_error"]++
			}
		} else {
			for i, outcome := range outcomes {
				if !outcome.Applied {
					report.Skips["alias_skip"]++
					continue
				}
				report.Twins.Mechanical++
				report.Aliases = append(report.Aliases, PairEntry{Query: aliasActions[i].AliasName, Target: aliasActions[i].Canonical, Reassigned: outcome.Reassigned, Reason: "deterministic"})
				r.logger.Info("", "tag reconcile: aliased twin %q onto %q (%d documents)", aliasActions[i].AliasName, aliasActions[i].Canonical, outcome.Reassigned)
			}
		}
	}

	if len(pendingRows) > 0 {
		if err := r.tag.RecordIdentityEvidence(ctx, pendingRows); err != nil {
			r.logger.Error("", "tag reconcile: twins: record %d pending pairs failed: %v", len(pendingRows), err)
			report.Skips["identity_evidence_error"] += len(pendingRows)
		} else {
			report.Twins.Pending += len(pendingRows)
		}
	}
}

// boundTwinAliases truncates the twin alias actions to the run's document budget, using each loser's live
// mass as the re-pointing estimate the pair arm also uses; a mass lookup failure drops the whole batch for
// the run and the pairs past the budget are tallied under Capped.
func (r *Reconciler) boundTwinAliases(ctx context.Context, cfg *config.Config, actions []tags.AliasAction, tagID map[string]int64, report *Report) []tags.AliasAction {
	ids := make([]int64, 0, len(actions))
	for _, action := range actions {
		ids = append(ids, tagID[action.AliasName])
	}
	mass, err := tags.NewStore(r.client.Queries).LiveMass(ctx, ids)
	if err != nil {
		r.logger.Error("", "tag reconcile: twins: live mass lookup failed, arm skipped: %v", err)
		report.Skips["alias_error"] += len(actions)
		return nil
	}
	budget := cfg.Enricher.TagReconcile.MaxRetag
	var kept []tags.AliasAction
	for i, action := range actions {
		if budget <= 0 {
			report.Capped += len(actions) - i
			break
		}
		kept = append(kept, action)
		budget -= int(mass[tagID[action.AliasName]])
	}
	return kept
}

// settledTwinPairs returns the orientation-free keys of the pairs already settled at the current rule-set
// version, so the arm never re-proposes a pair the identity machinery has judged; a settled same-intent
// verdict names the pair whichever way it was stored.
func (r *Reconciler) settledTwinPairs(ctx context.Context, names []string) (map[string]struct{}, error) {
	if len(names) == 0 {
		return map[string]struct{}{}, nil
	}
	rows, err := r.client.Queries.LatestTagIdentityEventsForCandidates(ctx, database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     names,
	})
	if err != nil {
		return nil, err
	}
	settled := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.Kind != tags.IdentityKindSameIntent || !row.Partner.Valid {
			continue
		}
		settled[twinPairKey(row.Candidate, row.Partner.String)] = struct{}{}
	}
	return settled, nil
}

// twinPairKey is the orientation-free key for a candidate pair, so a lookup matches either stored order.
func twinPairKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "\x00" + b
}

// sweepKBMints drains the zero-evidence provisional backlog: for each provisional tag that never got a
// same-intent judgment, the knowledge base's exact and similar neighbours that already exist in the store
// become pending pair rows, exactly like the birth-path mint. Identity-held names are skipped like every
// other destructive pass, so a minted pair never re-judges a hold. It mints only — the existing resolver
// judges the pairs and applies folds through the curation surface — and a report-only run counts without
// writing.
func (r *Reconciler) sweepKBMints(ctx context.Context, cfg *config.Config, report *Report) {
	if r.kb == nil {
		return
	}
	budget := cfg.Enricher.TagReconcile.MaxRejudge
	if budget <= 0 {
		return
	}

	names, err := r.client.ListProvisionalTagsWithoutPairEvidence(ctx, int32(budget))
	if err != nil {
		r.logger.Error("", "tag reconcile: list provisional tags without pair evidence: %v", err)
		return
	}
	if len(names) == 0 {
		return
	}

	// a hold withholds its name from the destructive and review paths under any rule-set version, so a
	// minted pair here would let the resolver alias away a value the other passes leave standing
	held, err := tags.IdentityHeldNamesAnyVersion(ctx, r.client.Queries, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: kb mint: identity hold lookup failed, sweep skipped: %v", err)
		return
	}

	storeTags, err := r.client.ListAllTags(ctx)
	if err != nil {
		r.logger.Error("", "tag reconcile: list store tags for kb mint sweep: %v", err)
		return
	}
	storeNames := make([]string, 0, len(storeTags))
	for _, t := range storeTags {
		storeNames = append(storeNames, t.Name)
	}
	byKey := tags.StoreNames(storeNames)

	heldCount := 0
	for _, name := range names {
		if _, isHeld := held[name]; isHeld {
			heldCount++
			r.logger.Debug("", "tag reconcile: kb mint skip %q (identity held)", name)
			continue
		}
		edges, err := r.kb.Neighbours(ctx, name, []kb.Family{kb.FamilyExact, kb.FamilySimilar})
		if err != nil {
			r.logger.Warn("", "tag reconcile: kb mint probe for %q failed: %v", name, err)
			continue
		}
		targets := admission.KBPairTargets(edges, byKey, admission.KBMaxPairsPerCandidate)
		if len(targets) == 0 {
			r.logger.Debug("", "tag reconcile: kb mint %q no store neighbour (edges=%d)", name, len(edges))
			continue
		}
		r.logger.Debug("", "tag reconcile: kb mint %q -> %v", name, targets)
		for _, target := range targets {
			if report.ReportOnly {
				report.KBMinted++
				continue
			}
			if _, err := r.client.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
				Kind:           tags.IdentityKindSameIntent,
				Candidate:      name,
				Partner:        sql.NullString{String: target, Valid: true},
				Criteria:       json.RawMessage("{}"),
				RuleSetVersion: tags.IdentityRuleSetVersion,
			}); err != nil {
				r.logger.Error("", "tag reconcile: kb mint row for %q/%q failed: %v", name, target, err)
				continue
			}
			report.KBMinted++
		}
	}
	r.logger.Info("", "tag reconcile: kb mint sweep: worklist=%d held=%d minted=%d report_only=%t",
		len(names), heldCount, report.KBMinted, report.ReportOnly)
}

// sweepKBNotSubject retires stored knowledge-base values the judge answered are not a subject matter:
// origin='kb' and the latest recorded rubric, under any policy version, answering subject_matter=false
// with no abstention. A value carrying an operator decision — an acceptance or operator standing — is the
// only exemption and is counted as protected, never removed (operator decisions supersede every other
// policy and mechanism). The removal takes the tag row, its document assignments and every recorded
// verdict for the name, with no blocklist entry, so enrichment may propose the value again and a future
// document judges it fresh; report-only runs list the planned removals without acting.
func (r *Reconciler) sweepKBNotSubject(ctx context.Context, report *Report) {
	rows, err := r.client.ListTagsByOrigin(ctx, tags.TagOriginKB)
	if err != nil {
		r.logger.Error("", "tag reconcile: list knowledge-base tags: %v", err)
		return
	}
	report.KBNotSubject.Worklist = len(rows)
	if len(rows) == 0 {
		return
	}
	names := make([]string, len(rows))
	for i, t := range rows {
		names[i] = t.Name
	}
	events, err := r.client.LatestQualityEventsAnyVersionForNames(ctx, names)
	if err != nil {
		r.logger.Error("", "tag reconcile: knowledge-base verdict lookup: %v", err)
		return
	}
	criteria := make(map[string]json.RawMessage, len(events))
	for _, e := range events {
		criteria[e.TagName] = e.Criteria
	}
	for _, t := range rows {
		c, ok := criteria[t.Name]
		if !ok || !admission.RetireKBNotSubject(true, c) {
			continue
		}
		if t.AcceptedAt.Valid || t.StandingSource == tags.StandingOperator {
			report.KBNotSubject.Protected++
			r.logger.Info("", "tag reconcile: kb not-subject %q is protected by an operator decision — kept", t.Name)
			continue
		}
		if report.ReportOnly {
			report.KBNotSubject.Planned++
			report.PlannedKBRemovals = append(report.PlannedKBRemovals, RetentionEntry{Name: t.Name, Reason: admission.ReasonKBNotSubject})
			r.logger.Info("", "tag reconcile (report-only): would retire kb not-subject %q", t.Name)
			continue
		}
		outcome, err := r.tag.RemoveKBNotSubject(ctx, t.ID)
		if err != nil {
			report.KBNotSubject.Failed++
			r.logger.Error("", "tag reconcile: retire kb not-subject %q: %v", t.Name, err)
			continue
		}
		switch outcome {
		case curation.KBNotSubjectRemoved:
			report.KBNotSubject.Removed++
			report.KBRemoved = append(report.KBRemoved, RetentionEntry{Name: t.Name, Reason: admission.ReasonKBNotSubject})
			r.logger.Info("", "tag reconcile: retired kb not-subject %q (evidence removed)", t.Name)
		case curation.KBNotSubjectProtected:
			report.KBNotSubject.Protected++
			r.logger.Info("", "tag reconcile: kb not-subject %q is protected by an operator decision — kept", t.Name)
		default:
			report.KBNotSubject.Skipped++
		}
	}
	r.logger.Info("", "tag reconcile: kb not-subject arm: worklist=%d removed=%d planned=%d protected=%d skipped=%d failed=%d report_only=%t",
		report.KBNotSubject.Worklist, report.KBNotSubject.Removed, report.KBNotSubject.Planned,
		report.KBNotSubject.Protected, report.KBNotSubject.Skipped, report.KBNotSubject.Failed, report.ReportOnly)
}
