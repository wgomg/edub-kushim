package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/kb"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
)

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
			report.PlannedKBRemovals = append(report.PlannedKBRemovals, RetentionEntry{Name: t.Name, Reason: tags.ReasonKBNotSubject})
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
		case tags.KBNotSubjectRemoved:
			report.KBNotSubject.Removed++
			report.KBRemoved = append(report.KBRemoved, RetentionEntry{Name: t.Name, Reason: tags.ReasonKBNotSubject})
			r.logger.Info("", "tag reconcile: retired kb not-subject %q (evidence removed)", t.Name)
		case tags.KBNotSubjectProtected:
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
