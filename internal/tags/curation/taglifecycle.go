package curation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

// Update renames tags in bulk, returning one result per pair (invalid,
// not found, no-op, conflict, or updated). Renamed promoted tags are
// re-embedded and their old names leave the matcher store.
func (s *Tag) Update(ctx context.Context, pairs []tags.TagUpdatePair) ([]types.UpdateResult[database.Tag], error) {
	results := make([]types.UpdateResult[database.Tag], len(pairs))
	var newNames []string
	type rename struct {
		idx     int
		oldName string
		name    string
	}
	var renames []rename

	allTags, err := s.client.Queries.ListAllTags(ctx)
	if err != nil {
		return nil, errs.FromDB(err, "load all tags")
	}
	tagMap := make(map[int64]database.Tag, len(allTags))
	nameMap := make(map[string]database.Tag, len(allTags))
	for _, t := range allTags {
		tagMap[t.ID] = t
		nameMap[t.Name] = t
	}

	for i, p := range pairs {
		name := textnorm.NormalizeTag(p.Name)
		if name == "" {
			results[i] = types.UpdateResult[database.Tag]{Status: types.UpdateInvalid}
			continue
		}

		old, ok := tagMap[p.ID]
		if !ok {
			results[i] = types.UpdateResult[database.Tag]{Status: types.UpdateNotFound}
			continue
		}

		if name == old.Name {
			results[i] = types.UpdateResult[database.Tag]{Entity: old, Status: types.Noop}
			continue
		}

		if existing, ok := nameMap[name]; ok && existing.ID != p.ID {
			results[i] = types.UpdateResult[database.Tag]{Entity: existing, Status: types.UpdateConflict}
			continue
		}

		if err := s.client.Queries.UpdateTag(ctx, database.UpdateTagParams{
			Name: textnorm.NormalizeTag(name),
			ID:   p.ID,
		}); err != nil {
			if errs.IsConstraint(err) {
				var existing database.Tag
				if e, ok := nameMap[name]; ok {
					existing = e
				}
				results[i] = types.UpdateResult[database.Tag]{Entity: existing, Status: types.UpdateConflict}
				continue
			}
			return nil, errs.FromDB(err, "update tag")
		}

		if old.PromotedAt.Valid {
			newNames = append(newNames, name)
		}
		renames = append(renames, rename{idx: i, oldName: old.Name, name: name})
	}

	for _, r := range renames {
		if err := s.embedder.RemoveFromStore(ctx, []string{r.oldName}); err != nil {
			s.logger.Error("", "tag service: remove from store: %v", err)
		}
	}

	if len(newNames) > 0 {
		s.encodeAndAddBatch(ctx, newNames)
	}

	for _, r := range renames {
		updatedTag := database.Tag{
			ID:   pairs[r.idx].ID,
			Name: r.name,
		}
		results[r.idx] = types.UpdateResult[database.Tag]{Entity: updatedTag, Status: types.Updated}
	}

	return results, nil
}

// Delete removes tags and records each name in the deleted-tag blocklist
// (kind blocked) so the same vocabulary is not recreated silently; their
// names leave the matcher store.
func (s *Tag) Delete(ctx context.Context, ids []int64) ([]types.DeleteResult, error) {
	results := make([]types.DeleteResult, len(ids))

	allTags, err := s.client.Queries.ListAllTags(ctx)
	if err != nil {
		return nil, errs.FromDB(err, "load all tags")
	}
	tagMap := make(map[int64]database.Tag, len(allTags))
	for _, t := range allTags {
		tagMap[t.ID] = t
	}

	for i, id := range ids {
		tag, ok := tagMap[id]
		if !ok {
			results[i] = types.DeleteResult{ID: id, Status: types.DeleteNotFound}
			continue
		}

		if err := s.client.Queries.DeleteTag(ctx, id); err != nil {
			return nil, errs.FromDB(err, "delete tag")
		}

		if err := s.client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
			Name: textnorm.NormalizeTag(tag.Name),
			Kind: DeletedTagKindBlocked,
		}); err != nil {
			s.logger.Error("", "tag service: record deleted tag %q: %v", tag.Name, err)
		}

		if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
			s.logger.Error("", "tag service: remove from store: %v", err)
		}
		results[i] = types.DeleteResult{ID: id, Status: types.Deleted}
	}

	return results, nil
}

// Retire removes one provisional value from the store without recording its name in the blocklist: the
// row and its document assignments go and the name leaves the matcher store, but enrichment may propose
// the value again. The row is locked and re-checked, so a value promoted concurrently is refused
// (RetirePromoted) rather than deleted; dropping the standing of a promoted value is Demote's
// operation, and it keeps the row.
func (s *Tag) Retire(ctx context.Context, id int64) (types.RetireStatus, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return types.RetireNotFound, errs.FromDB(err, "begin retire tag")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return types.RetireNotFound, nil
		}
		return types.RetireNotFound, errs.FromDB(err, "lock retired tag")
	}
	if tag.PromotedAt.Valid {
		return types.RetirePromoted, nil
	}

	if err := txQ.DeleteTag(ctx, id); err != nil {
		return types.RetireNotFound, errs.FromDB(err, "retire tag")
	}
	if err := tx.Commit(); err != nil {
		return types.RetireNotFound, errs.FromDB(err, "commit retire tag")
	}

	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		s.logger.Error("", "tag service: remove retired tag %q from store: %v", tag.Name, err)
	}
	s.logger.Info("", "tagquality[%s]: retire %q (reason=human-retire)", analyzer.TagQualityVersion, tag.Name)
	return types.RetireRetired, nil
}

// RemoveKBNotSubject removes one stored knowledge-base value the judge answered is not a subject matter,
// together with every quality verdict recorded for its name under any policy version: those rows were
// written by the defective retire and should never have existed. The row is locked and the condition is
// re-checked, so a value whose origin or verdict changed under the scan is skipped, and a value carrying
// an operator decision — an acceptance or operator standing — is reported as protected and kept, never
// removed (docs/adr/0013-operator-adjudications-outrank-versioned-verdicts.md). Removal keeps the retire
// semantics: the row and its document assignments go and the name leaves the matcher store, with no
// blocklist entry, so enrichment may propose the value again and a future document judges it fresh.
func (s *Tag) RemoveKBNotSubject(ctx context.Context, id int64) (tags.KBNotSubjectOutcome, error) {
	tx, err := s.client.BeginTx(ctx, nil)
	if err != nil {
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "begin kb not-subject removal")
	}
	defer tx.Rollback()
	txQ := s.client.WithTx(tx)

	tag, err := txQ.GetTagForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return tags.KBNotSubjectSkipped, nil
		}
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "lock kb not-subject tag")
	}
	if tag.Origin != tags.TagOriginKB {
		return tags.KBNotSubjectSkipped, nil
	}
	if tag.AcceptedAt.Valid || tag.StandingSource == tags.StandingOperator {
		return tags.KBNotSubjectProtected, nil
	}
	rows, err := txQ.LatestQualityEventsAnyVersionForNames(ctx, []string{tag.Name})
	if err != nil {
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "read kb not-subject verdict")
	}
	if len(rows) == 0 {
		return tags.KBNotSubjectSkipped, nil
	}
	var criteria analyzer.TagQualityCriteria
	if err := json.Unmarshal(rows[0].Criteria, &criteria); err != nil {
		return tags.KBNotSubjectSkipped, nil
	}
	answers, ok := criteria.Result()
	if !ok || !tags.KBNotSubjectRetire(true, answers.SubjectMatter, answers.Defer) {
		return tags.KBNotSubjectSkipped, nil
	}

	if err := txQ.DeleteTag(ctx, id); err != nil {
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "remove kb not-subject tag")
	}
	if _, err := txQ.DeleteQualityEventsByName(ctx, []string{tag.Name}); err != nil {
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "remove kb not-subject evidence")
	}
	if err := tx.Commit(); err != nil {
		return tags.KBNotSubjectSkipped, errs.FromDB(err, "commit kb not-subject removal")
	}

	if err := s.embedder.RemoveFromStore(ctx, []string{tag.Name}); err != nil {
		s.logger.Error("", "tag service: remove kb not-subject tag %q from store: %v", tag.Name, err)
	}
	s.logger.Info("", "tagquality[%s]: retire %q (reason=kb_not_subject)", analyzer.TagQualityVersion, tag.Name)
	return tags.KBNotSubjectRemoved, nil
}
