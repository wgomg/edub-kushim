package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

// Create plans and applies registrations for the names in one transaction: conflicts resolve to the
// existing tag, aliases apply to their canonical, and new tags are born (provisional where the identity
// machinery flags them) and embedded into the matcher store. A name carrying a recorded operator split
// rule is substituted by its recorded parts before the plan is built, so the results describe the parts
// and never the submitted name. standingSource records the provenance of any promotion the registration
// performs: an operator-created value keeps its standing through any later criteria-version
// re-judgments, an automatic one does not.
func (s *Tag) Create(ctx context.Context, names []string, standingSource string) ([]types.CreateResult[database.Tag], error) {
	return s.create(ctx, names, false, standingSource)
}

// CreateAndUnblock is Create plus clearing the deleted-tag blocklist
// entries of everything it created, resolved or aliased, so the
// cleared-blocklist path keeps working. The blocklist re-check inside the
// plan is exempted for the same reason.
func (s *Tag) CreateAndUnblock(ctx context.Context, names []string) ([]types.CreateResult[database.Tag], error) {
	results, err := s.create(ctx, names, true, tags.StandingOperator)
	if err != nil {
		return nil, err
	}
	for _, r := range results {
		switch r.Status {
		case types.Created, types.Conflict, types.Apply, types.Alias:
		default:
			continue
		}
		if err := s.client.Queries.DeleteDeletedTag(ctx, r.Entity.Name); err != nil {
			return nil, errs.FromDB(err, "clear deleted tag "+r.Entity.Name)
		}
	}
	return results, nil
}

func (s *Tag) create(ctx context.Context, names []string, ignoreBlocklist bool, standingSource string) ([]types.CreateResult[database.Tag], error) {
	plan, err := s.buildPlan(ctx, s.client.Queries, names, ignoreBlocklist)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return nil, errs.FromDB(err, "begin tag create")
	}
	defer tx.Rollback()

	txQ := s.client.Queries.WithTx(tx)
	results, newNames, err := s.CreatePlannedTx(ctx, txQ, plan, false, standingSource)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, errs.FromDB(err, "commit tag create")
	}

	if len(newNames) > 0 {
		s.encodeAndAddBatch(ctx, newNames)
	}
	return results, nil
}

// PlanRegistration plans the registrations for the names without running any judging call in the
// request: identity evidence is recorded and judgement happens out of band. A name carrying a recorded
// operator split rule is planned as its recorded parts, exactly as Create plans it.
func (s *Tag) PlanRegistration(ctx context.Context, names []string) (tags.Plan, error) {
	return s.buildPlan(ctx, s.client.Queries, names, false)
}

func (s *Tag) buildPlan(ctx context.Context, q *database.Queries, names []string, ignoreBlocklist bool) (tags.Plan, error) {
	// a recorded operator split rule is a standing application: the birth applies its parts instead of
	// the ruled name, so the plan resolves the parts exactly as it would an operator-typed name
	expanded, err := tags.NewRuleExpansion(q, s.logger, analyzer.TagSplitVersion).Expand(ctx, names, "")
	if err != nil {
		return tags.Plan{}, errs.FromDB(err, "load operator split rules")
	}
	view, err := s.storeView(ctx, q, expanded, ignoreBlocklist)
	if err != nil {
		return tags.Plan{}, err
	}
	plan := tags.PlanDeterministic(expanded, view)
	plan.SkipBlocklistCheck = ignoreBlocklist
	return plan, nil
}

func (s *Tag) storeView(ctx context.Context, q *database.Queries, names []string, ignoreBlocklist bool) (tags.StoreView, error) {
	allTags, err := q.ListAllTags(ctx)
	if err != nil {
		return tags.StoreView{}, errs.FromDB(err, "load existing tags")
	}
	view := tags.StoreView{
		Names:   make([]string, 0, len(allTags)),
		Aliases: map[string]string{},
		Blocked: map[string]struct{}{},
	}
	for _, t := range allTags {
		view.Names = append(view.Names, t.Name)
	}

	aliases, err := tags.ResolveAliases(ctx, q, names)
	if err != nil {
		return tags.StoreView{}, errs.FromDB(err, "load tag aliases")
	}
	view.Aliases = aliases

	if !ignoreBlocklist {
		deleted, err := q.ListAllDeletedTags(ctx)
		if err != nil {
			return tags.StoreView{}, errs.FromDB(err, "load deleted tags")
		}
		for _, row := range deleted {
			view.Blocked[row.Name] = struct{}{}
		}
	}
	return view, nil
}

// CreatePlannedTx applies a planned registration set inside the caller's transaction: it resolves each
// disposition against the live store, writes the plan's aliases, records identity evidence, and promotes
// non-provisional new tags unless quarantined, recording standingSource as the promotion provenance
// (operator for an explicit create, auto for the enrichment path). It returns the registration results
// and the names it created.
func (s *Tag) CreatePlannedTx(ctx context.Context, q *database.Queries, plan tags.Plan, quarantined bool, standingSource string) ([]types.CreateResult[database.Tag], []string, error) {
	results := make([]types.CreateResult[database.Tag], len(plan.Registrations))
	var newNames []string
	var promoteIDs []int64

	existingTags, err := q.ListAllTags(ctx)
	if err != nil {
		return nil, nil, errs.FromDB(err, "load existing tags")
	}
	existingMap := make(map[string]database.Tag, len(existingTags))
	byKey := make(map[string]database.Tag, len(existingTags))
	for _, t := range existingTags {
		existingMap[t.Name] = t
		if _, ok := byKey[tags.Key(t.Name)]; !ok {
			byKey[tags.Key(t.Name)] = t
		}
	}

	aliasNames := make([]string, 0, len(plan.Registrations)+len(plan.Aliases))
	for _, reg := range plan.Registrations {
		if name := textnorm.NormalizeTag(reg.Name); name != "" {
			aliasNames = append(aliasNames, name)
		}
	}
	for _, action := range plan.Aliases {
		if name := textnorm.NormalizeTag(action.AliasName); name != "" {
			aliasNames = append(aliasNames, name)
		}
	}
	aliases, err := tags.ResolveAliases(ctx, q, aliasNames)
	if err != nil {
		return nil, nil, errs.FromDB(err, "load tag aliases")
	}

	blocked := map[string]struct{}{}
	if !plan.SkipBlocklistCheck {
		deleted, err := q.ListAllDeletedTags(ctx)
		if err != nil {
			return nil, nil, errs.FromDB(err, "load deleted tags")
		}
		for _, row := range deleted {
			blocked[row.Name] = struct{}{}
		}
	}

	for i, reg := range plan.Registrations {
		name := textnorm.NormalizeTag(reg.Name)

		if reg.Disposition == tags.DispositionInvalid {
			results[i] = types.CreateResult[database.Tag]{Status: types.Invalid}
			continue
		}
		if reg.Disposition == tags.DispositionAlias {
			canonical, ok := existingMap[textnorm.NormalizeTag(reg.Resolved)]
			if !ok {
				results[i] = types.CreateResult[database.Tag]{Status: types.Invalid}
				continue
			}
			results[i] = types.CreateResult[database.Tag]{Entity: canonical, Status: types.Alias}
			continue
		}
		if name == "" {
			results[i] = types.CreateResult[database.Tag]{Status: types.Invalid}
			continue
		}
		if _, isBlocked := blocked[name]; isBlocked {
			results[i] = types.CreateResult[database.Tag]{Status: types.Invalid}
			continue
		}

		if canonicalName, ok := aliases[name]; ok {
			canonical, ok := existingMap[canonicalName]
			if !ok {
				results[i] = types.CreateResult[database.Tag]{Status: types.Invalid}
				continue
			}
			results[i] = types.CreateResult[database.Tag]{Entity: canonical, Status: types.Apply}
			continue
		}

		if existing, ok := existingMap[name]; ok {
			results[i] = types.CreateResult[database.Tag]{Entity: existing, Status: types.Conflict}
			continue
		}

		if reg.Resolved != "" {
			if canonical, ok := existingMap[textnorm.NormalizeTag(reg.Resolved)]; ok {
				status := types.Apply
				if reg.Disposition == tags.DispositionConflict {
					status = types.Conflict
				}
				results[i] = types.CreateResult[database.Tag]{Entity: canonical, Status: status}
				continue
			}
		}

		if existing, ok := byKey[tags.Key(name)]; ok && existing.Name != name {
			results[i] = types.CreateResult[database.Tag]{Entity: existing, Status: types.Apply}
			continue
		}

		id, err := q.CreateTagWithOrigin(ctx, database.CreateTagWithOriginParams{
			Name:   textnorm.NormalizeTag(name),
			Origin: tagOrigin(reg, standingSource),
		})
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				existing, err := q.GetTagByName(ctx, name)
				if err != nil {
					return nil, nil, errs.FromDB(err, "get tag by name after conflict "+name)
				}
				results[i] = types.CreateResult[database.Tag]{Entity: existing, Status: types.Conflict}
				continue
			}
			return nil, nil, errs.FromDB(err, "create tag "+name)
		}

		created := database.Tag{ID: id, Name: name}
		existingMap[name] = created
		if _, ok := byKey[tags.Key(name)]; !ok {
			byKey[tags.Key(name)] = created
		}
		results[i] = types.CreateResult[database.Tag]{Entity: created, Status: types.Created}
		newNames = append(newNames, name)
		if !reg.Provisional {
			promoteIDs = append(promoteIDs, id)
		}
	}

	for _, action := range plan.Aliases {
		if _, isBlocked := blocked[textnorm.NormalizeTag(action.AliasName)]; isBlocked {
			continue
		}
		if _, err := s.applyAliasAction(ctx, q, existingMap, action); err != nil {
			return nil, nil, err
		}
	}

	if err := s.recordIdentityEvidence(ctx, q, plan.Evidence); err != nil {
		return nil, nil, err
	}

	if err := s.recordCompositionEvidence(ctx, q, plan.Composition); err != nil {
		return nil, nil, err
	}

	if !quarantined && len(promoteIDs) > 0 {
		if _, err := q.PromoteTags(ctx, database.PromoteTagsParams{
			StandingSource: standingSource,
			TagIds:         promoteIDs,
		}); err != nil {
			return nil, nil, errs.FromDB(err, "promote new tags")
		}
	}

	return results, newNames, nil
}

// RecordCompositionEvidence is the reconcile sweep's write path for decomposition verdicts: rows are
// normalized and keyed exactly as the emission path's, so the two writers stay interchangeable.
func (s *Tag) RecordCompositionEvidence(ctx context.Context, rows []tags.CompositionRow) error {
	return s.recordCompositionEvidence(ctx, s.client.Queries, rows)
}

// recordCompositionEvidence writes the plan's decomposition verdicts as evidence rows, keying candidate
// and part names by the stored name so the promotion hold and the review surface, which look a compound
// up by its store tag name, can match it. The reconstructibility signal is written only when the caller
// recorded one; empty parts encode as an empty JSON array, never null, and a rejected name's row stays.
func (s *Tag) recordCompositionEvidence(ctx context.Context, q *database.Queries, rows []tags.CompositionRow) error {
	for _, row := range rows {
		candidate := tags.StoredName(row.Candidate)
		if candidate == "" {
			continue
		}
		parts := make([]string, 0, len(row.Parts))
		for _, part := range row.Parts {
			if p := tags.StoredName(part); p != "" {
				parts = append(parts, p)
			}
		}
		encoded, err := json.Marshal(parts)
		if err != nil {
			return fmt.Errorf("encode tag composition parts %s: %w", candidate, err)
		}
		// a judge_unavailable keep is the undecided pending class: no verdict exists yet, so it carries no model
		// until a judge answers; every other composition row must name the model that decided it
		var model sql.NullString
		if row.Model != "" || row.Reason != tags.CompositionReasonJudgeUnavailable {
			cell, ok := tags.VerdictModelColumn(s.logger, "", "composition "+candidate, row.Model)
			if !ok {
				continue
			}
			model = cell
		}
		var reconstructible sql.NullBool
		if row.Reconstructible != nil {
			reconstructible = sql.NullBool{Bool: *row.Reconstructible, Valid: true}
		}
		// an absent reading records the empty object, so a row always says the decision ran with no evidence
		reading := json.RawMessage("{}")
		if row.Reading != nil {
			encoded, err := json.Marshal(row.Reading)
			if err != nil {
				return fmt.Errorf("encode tag composition reading %s: %w", candidate, err)
			}
			reading = encoded
		}
		// the sweep decides compounds with no emitting document; a zero id records NULL, not a fabricated one
		var documentID sql.NullInt64
		if row.DocumentID != 0 {
			documentID = sql.NullInt64{Int64: row.DocumentID, Valid: true}
		}
		if err := q.InsertTagCompositionEvent(ctx, database.InsertTagCompositionEventParams{
			DocumentID:      documentID,
			Candidate:       candidate,
			Parts:           encoded,
			Disposition:     string(row.Disposition),
			Reason:          row.Reason,
			CriteriaVersion: row.CriteriaVersion,
			Model:           model,
			Reconstructible: reconstructible,
			Reading:         reading,
		}); err != nil {
			return errs.FromDB(err, "insert tag composition event "+candidate)
		}
	}
	return nil
}

// tagOrigin resolves the origin a registration's birth records: the registration's explicit marker when
// set, the operator marker for an explicit create, and the analyzer marker for the enrichment path.
func tagOrigin(reg tags.Registration, standingSource string) string {
	if reg.Origin != "" {
		return reg.Origin
	}
	if standingSource == tags.StandingOperator {
		return tags.TagOriginOperator
	}
	return tags.TagOriginAnalyzer
}
