package curation

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/types"
)

// Accept waives one provisional value's review deferral at an operator's request: when the value's latest
// current-version verdict deferred the value and no identity or composition hold still withholds it from
// promotion, accepted_at is stamped so the promotion floor decides instead of the review queue. The waiver
// is durable: a later verdict — a rubric version change or a re-judge — never re-opens the deferral while
// the stamp is set, and only promotion (which consumes it), an operator reject, or an operator retire ends
// it. A value that already carries the stamp is refused as already accepted. The hold refusals exist
// because waiving the deferral alone could not move a held value; a promoted value keeps Demote as its
// path. The row is locked and re-checked, so concurrent promotions and acceptances are refused rather
// than overwritten. A keep-demoted stamp is cleared in the same write, so a later operator acceptance
// supersedes that decision instead of leaving an acceptance the sweep never sees. The verdict stays in
// the journal untouched — only the standing stamp records the operator's decision.
func (s *Tag) Accept(ctx context.Context, id int64) (types.AcceptStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "begin accept tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.AcceptNotFound, nil
		}
		return types.AcceptNotFound, errs.FromDB(err, "lock accepted tag")
	}
	if tag.PromotedAt.Valid {
		return types.AcceptNotProvisional, nil
	}
	if tag.AcceptedAt.Valid {
		return types.AcceptAlready, nil
	}

	verdicts, err := txQ.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: analyzer.TagQualityVersion,
		TagNames:      []string{tag.Name},
	})
	if err != nil {
		return types.AcceptNotDeferred, errs.FromDB(err, "load accept verdict")
	}
	if len(verdicts) == 0 || !verdicts[0].Outcome.Valid ||
		verdicts[0].Outcome.String != tags.AdmissionDefer.String() {
		return types.AcceptNotDeferred, nil
	}

	held, err := tags.IdentityHeldNamesAnyVersion(ctx, txQ, []string{tag.Name})
	if err != nil {
		return types.AcceptHeld, errs.FromDB(err, "load accept identity hold")
	}
	compositionHeld, err := tags.CompositionHeldNames(ctx, txQ, []string{tag.Name}, analyzer.TagSplitVersion)
	if err != nil {
		return types.AcceptHeld, errs.FromDB(err, "load accept composition hold")
	}
	if _, ok := held[tag.Name]; ok {
		return types.AcceptHeld, nil
	}
	if _, ok := compositionHeld[tag.Name]; ok {
		return types.AcceptHeld, nil
	}

	if err := txQ.AcceptTag(ctx, id); err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "accept tag")
	}
	if err := tx.Commit(); err != nil {
		return types.AcceptNotFound, errs.FromDB(err, "commit accept tag")
	}

	s.logger.Info("", "tagquality[%s]: accept %q (reason=human-accept)",
		analyzer.TagQualityVersion, tag.Name)
	return types.AcceptApplied, nil
}

// KeepDemoted records the operator's decision to keep one demoted value demoted: the floor-recovery
// prompt is withdrawn for this demotion episode and the value leaves the automatic promotion worklist.
// The original demotion reason is untouched, so the audit keeps naming the trigger, and promotion, a
// later acceptance, or either restore path clears the stamp and starts a fresh episode. Operator demotions
// are refused — they are standing decisions no rule re-derives — and so are accepted rows, whose promotion
// is already pending. The row is locked, so a concurrent promotion, acceptance or keep-demoted decision is
// refused rather than overwritten.
func (s *Tag) KeepDemoted(ctx context.Context, id int64) (types.KeepDemotedStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.KeepDemotedNotFound, errs.FromDB(err, "begin keep tag demoted")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.KeepDemotedNotFound, nil
		}
		return types.KeepDemotedNotFound, errs.FromDB(err, "lock keep-demoted tag")
	}
	if !tag.DemotedAt.Valid {
		return types.KeepDemotedNotDemoted, nil
	}
	if tag.DemotedReason.String == tags.DemotionOperator {
		return types.KeepDemotedNotEligible, nil
	}
	if tag.AcceptedAt.Valid {
		return types.KeepDemotedAccepted, nil
	}
	if tag.KeptDemotedAt.Valid {
		return types.KeepDemotedAlready, nil
	}

	if err := txQ.KeepDemotedTag(ctx, id); err != nil {
		return types.KeepDemotedNotFound, errs.FromDB(err, "keep tag demoted")
	}
	if err := tx.Commit(); err != nil {
		return types.KeepDemotedNotFound, errs.FromDB(err, "commit keep tag demoted")
	}

	s.logger.Info("", "tagquality[%s]: keep-demoted %q (reason=human-keep-demoted)",
		analyzer.TagQualityVersion, tag.Name)
	return types.KeepDemotedApplied, nil
}

// Promote promotes one provisional tag and embeds it; already-promoted and not-found cases are reported
// through the status, and reason goes to the audit log. The reason also decides the row's own standing
// provenance: the operator paths keep the promotion through later criteria-version re-judgments, the
// automatic paths stay re-judgeable.
func (s *Tag) Promote(ctx context.Context, id int64, reason string) (database.Tag, types.PromoteStatus, error) {
	tag, err := s.Get(ctx, id)
	if err != nil {
		if errs.KindOf(err) == errs.KindNotFound {
			return database.Tag{}, types.PromoteNotFound, nil
		}
		return database.Tag{}, types.PromoteNotFound, err
	}
	if tag.PromotedAt.Valid {
		return tag, types.PromoteAlreadyPromoted, nil
	}

	promoted, err := s.client.Queries.PromoteTags(ctx, database.PromoteTagsParams{
		StandingSource: tags.StandingSourceForPromoteReason(reason),
		TagIds:         []int64{id},
	})
	if err != nil {
		return tag, types.PromoteNotFound, errs.FromDB(err, "promote tag")
	}
	if promoted == 0 {
		return tag, types.PromoteAlreadyPromoted, nil
	}

	s.encodeAndAddBatch(ctx, []string{tag.Name})
	s.logger.Info("", "tagquality[%s]: promote %q (reason=%s)", analyzer.TagQualityVersion, tag.Name, reason)
	return tag, types.PromotePromoted, nil
}

// Demote withdraws one value's standing so it no longer influences retrieval or consolidation. The value,
// its documents, and its history stay, so promoting the same value again restores it. Seeded values, being
// operator-owned inventory, are refused rather than demoted.
func (s *Tag) Demote(ctx context.Context, id int64, reason string) (database.Tag, types.DemoteStatus, error) {
	tag, err := s.Get(ctx, id)
	if err != nil {
		if errs.KindOf(err) == errs.KindNotFound {
			return database.Tag{}, types.DemoteNotFound, nil
		}
		return database.Tag{}, types.DemoteNotFound, err
	}
	if !tag.PromotedAt.Valid {
		return tag, types.DemoteNotPromoted, nil
	}
	if tag.Seeded {
		return tag, types.DemoteSeeded, nil
	}

	demoted, err := s.client.Queries.DemoteTags(ctx, database.DemoteTagsParams{
		TagIds: []int64{id},
		Reason: reason,
	})
	if err != nil {
		return tag, types.DemoteNotFound, errs.FromDB(err, "demote tag")
	}
	if demoted == 0 {
		return tag, types.DemoteNotPromoted, nil
	}

	// store removal is best-effort like every other tag mutation: retry once to absorb a dropped write, then
	// log; the next promote re-adds the name and a matcher restart rebuilds the store from the table, so
	// even a persistent outage converges
	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		if retryErr := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); retryErr != nil {
			s.logger.Error("", "tag service: remove demoted tag %q from store: %v", tag.Name, retryErr)
		}
	}
	s.logger.Info("", "tagquality[%s]: demote %q (reason=%s rule_set=decision-%s)",
		analyzer.TagQualityVersion, tag.Name, reason, tags.DecisionRuleSetVersion)
	return tag, types.DemoteDemoted, nil
}

// clearRestoredJudgeRows removes demotion stamps and the current-version judge rows a restore clears: the
// quality verdicts and the composition judgments, never operator rows. It returns how many stamps it
// cleared, so a caller can distinguish a vanished row from a cleared one. The caller owns the transaction
// and the surrounding locks.
func clearRestoredJudgeRows(ctx context.Context, q *database.Queries, ids []int64, names []string) (int64, error) {
	cleared, err := q.ClearDemotionStamps(ctx, database.ClearDemotionStampsParams{
		TagIds:  ids,
		Reasons: tags.VerdictDemotionReasons,
	})
	if err != nil {
		return 0, errs.FromDB(err, "clear demotion stamps")
	}
	if _, err := q.DeleteCurrentQualityVerdicts(ctx, database.DeleteCurrentQualityVerdictsParams{
		Names:         names,
		PolicyVersion: analyzer.TagQualityVersion,
	}); err != nil {
		return 0, errs.FromDB(err, "delete restored verdicts")
	}
	stored := make([]string, 0, len(names))
	for _, name := range names {
		stored = append(stored, tags.StoredName(name))
	}
	if _, err := q.DeleteCurrentCompositionJudgments(ctx, database.DeleteCurrentCompositionJudgmentsParams{
		Candidates:      stored,
		CriteriaVersion: analyzer.TagSplitVersion,
	}); err != nil {
		return 0, errs.FromDB(err, "delete restored composition judgments")
	}
	return cleared, nil
}

// Restore clears one rule-driven demotion: the stamps are removed and the current-version judge rows —
// quality verdicts and composition judgments, never operator rows — are deleted, so the value returns to
// plain provisional standing with no demoted badge and the caller's re-judge task decides it fresh under
// the current rules. The re-judge is enqueued before the transaction commits, so a failed enqueue rolls it
// back instead of leaving a value restored with no fresh judgment. Mass-decay and operator demotions are
// refused — no rule re-derives them — and a promoted value has no demotion to clear. The row is locked, so
// a concurrent promotion or restore is refused rather than overwritten.
func (s *Tag) Restore(ctx context.Context, id int64, enqueue func() error) (types.RestoreStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.RestoreNotFound, errs.FromDB(err, "begin restore tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.RestoreNotFound, nil
		}
		return types.RestoreNotFound, errs.FromDB(err, "lock restored tag")
	}
	if tag.PromotedAt.Valid {
		return types.RestoreNotDemoted, nil
	}
	if !slices.Contains(tags.VerdictDemotionReasons, tag.DemotedReason.String) {
		return types.RestoreNotApplicable, nil
	}

	cleared, err := clearRestoredJudgeRows(ctx, txQ, []int64{id}, []string{tag.Name})
	if err != nil {
		return types.RestoreNotFound, err
	}
	if cleared == 0 {
		return types.RestoreNotDemoted, nil
	}
	if err := enqueue(); err != nil {
		return types.RestoreNotFound, err
	}
	if err := tx.Commit(); err != nil {
		return types.RestoreNotFound, errs.FromDB(err, "commit restore tag")
	}

	s.logger.Info("", "tagquality[%s]: restore %q (reason=human-restore)",
		analyzer.TagQualityVersion, tag.Name)
	return types.RestoreApplied, nil
}

// RestoreVerdictDemoted restores up to maxRows currently demoted values whose reason is rule-driven and
// reports how many matching values are still waiting, so one call is bounded like every other re-judge
// worklist and the operator repeats it to drain the backlog. The selected rows are locked, their stamps
// and current-version judge rows are cleared in one transaction, and the caller's enqueue runs before the
// commit so a failed enqueue rolls the whole batch back. Values demoted by mass decay or by an operator are
// never selected.
func (s *Tag) RestoreVerdictDemoted(ctx context.Context, maxRows int, enqueue func([]int64) error) (int, int64, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, errs.FromDB(err, "begin restore verdict-demoted tags")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	total, err := txQ.CountVerdictDemotedTags(ctx, tags.VerdictDemotionReasons)
	if err != nil {
		return 0, 0, errs.FromDB(err, "count verdict-demoted tags")
	}
	rows, err := txQ.ListVerdictDemotedTagsForUpdate(ctx, database.ListVerdictDemotedTagsForUpdateParams{
		Reasons: tags.VerdictDemotionReasons,
		MaxRows: int32(maxRows),
	})
	if err != nil {
		return 0, 0, errs.FromDB(err, "lock verdict-demoted tags")
	}
	if len(rows) == 0 {
		return 0, 0, nil
	}

	ids := make([]int64, 0, len(rows))
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		names = append(names, row.Name)
	}
	if _, err := clearRestoredJudgeRows(ctx, txQ, ids, names); err != nil {
		return 0, 0, err
	}
	if err := enqueue(ids); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, errs.FromDB(err, "commit restore verdict-demoted tags")
	}

	remaining := max(total-int64(len(rows)), 0)
	s.logger.Info("", "tagquality[%s]: restore %d verdict-demoted tags (remaining=%d)",
		analyzer.TagQualityVersion, len(rows), remaining)
	return len(rows), remaining, nil
}

// nameFilterPattern builds the ILIKE pattern for a name-contains filter; empty text leaves the name
// dimension unfiltered, which the queries' empty-pattern guard expects.
func nameFilterPattern(text string) string {
	if text == "" {
		return ""
	}
	return database.LikeContains(text)
}

// ListDeleted pages the deleted-tag blocklist by name substring with its total count; LIKE wildcards
// in the text are matched literally.
func (s *Tag) ListDeleted(ctx context.Context, text string, limit, offset int32) ([]database.DeletedTag, int64, error) {
	pattern := nameFilterPattern(text)
	rows, err := s.client.Queries.ListDeletedTags(ctx, database.ListDeletedTagsParams{
		NamePattern: pattern,
		PageLimit:   limit,
		PageOffset:  offset,
	})
	if err != nil {
		return nil, 0, errs.FromDB(err, "list deleted tags")
	}
	total, err := s.client.Queries.CountDeletedTags(ctx, pattern)
	if err != nil {
		return nil, 0, errs.FromDB(err, "count deleted tags")
	}
	return rows, total, nil
}

// RestoreDeleted clears a deleted-tag record and recreates the blocked tag through Create; a name
// carrying a recorded operator split rule is restored as its recorded parts instead.
func (s *Tag) RestoreDeleted(ctx context.Context, name string) (database.DeletedTag, error) {
	row, err := s.client.Queries.GetDeletedTag(ctx, name)
	if err != nil {
		return database.DeletedTag{}, errs.FromDB(err, "restore deleted tag")
	}
	if _, err := s.Create(ctx, []string{row.Name}, tags.StandingOperator); err != nil {
		return row, err
	}
	if err := s.client.Queries.DeleteDeletedTag(ctx, name); err != nil {
		return row, errs.FromDB(err, "restore deleted tag")
	}
	return row, nil
}

// RemoveFromStore drops the names from the matcher store's embeddings.
func (s *Tag) RemoveFromStore(ctx context.Context, names []string) error {
	return s.embedder.RemoveFromStore(ctx, names)
}

func (s *Tag) encodeAndAddBatch(ctx context.Context, names []string) {
	if err := s.embedder.AddToStore(ctx, names); err != nil {
		s.logger.Error("", "tag service: add to store: %v", err)
	}
}
