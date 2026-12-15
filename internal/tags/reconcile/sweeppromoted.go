package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
)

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
	// run fire an unbounded burst of store RPCs; whatever the bound defers stays on the worklist for the
	// next run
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
	verdictModel, ok := tags.VerdictModelColumn(r.logger, "", "tag "+name, model)
	if !ok {
		return criteria, pass, model, nil
	}
	stored, err := r.client.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       textnorm.NormalizeTag(name),
		Criteria:      criteria,
		Pass:          pass,
		Outcome:       sql.NullString{String: outcome, Valid: outcome != ""},
		VerdictModel:  verdictModel,
		PolicyVersion: analyzer.TagQualityVersion,
		Fresh:         true,
	})
	if err != nil {
		return nil, false, "", err
	}
	if stored > 0 {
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
