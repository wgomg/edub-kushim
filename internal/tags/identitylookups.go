package tags

import (
	"context"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

// ResolveAliases maps each normalized name to its canonical form through
// the alias table; names without an alias are absent from the result.
func ResolveAliases(ctx context.Context, q *database.Queries, names []string) (map[string]string, error) {
	normalized := distinctNames(names, textnorm.NormalizeTag)
	if len(normalized) == 0 {
		return map[string]string{}, nil
	}

	rows, err := q.ResolveTagAliasNames(ctx, normalized)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.AliasName] = row.CanonicalName
	}
	return out, nil
}

// IdentityHold is one withheld candidate's review detail: the live store anchor its refused fold targeted,
// and the judge's fold-relation class behind the refusal (empty when the verdict predates the question).
type IdentityHold struct {
	Anchor    string
	FoldClass string
}

// IdentityPair is one listed name's latest decided same-intent pair under the current rule set: the
// partner label, the judge's relation, and the winner label a same_concept canonical direction names —
// empty when the relation is not same_concept or the direction is a tie or absent. Mechanically resolved
// pairs record no relation and are never reported.
type IdentityPair struct {
	Partner   string
	Relation  types.TagRelation
	Canonical string
}

// IdentityHeldNames maps each held candidate name to the live store value its refused fold targeted and the
// judged fold-relation class beside it. It reads the current rule set only and serves the re-judge path,
// which asks whether a fresh, current-stamp verdict withheld the name; every destructive and review
// consumer uses IdentityHeldNamesAnyVersion instead. A name is held when, under the current rule set, the
// latest fold_gate verdict rejected the fold or the latest base_form verdict leaves the name standing, and
// the proposal's target is a live tag — either refusal blocks the fold. An operator separation outranks a
// later refusal of the same (candidate, anchor) pair from any rule-set version, so a criteria-version bump
// cannot re-impose a hold the operator cleared; a refusal naming a different anchor is a new claim and
// withholds as usual. Unheld names are absent from the result; empty input returns an empty map.
func IdentityHeldNames(ctx context.Context, q *database.Queries, names []string) (map[string]IdentityHold, error) {
	normalized := distinctNames(names, textnorm.NormalizeTag)
	if len(normalized) == 0 {
		return map[string]IdentityHold{}, nil
	}

	rows, err := q.ListIdentityHeldNames(ctx, database.ListIdentityHeldNamesParams{
		RuleSetVersion: IdentityRuleSetVersion,
		Kinds:          IdentityHoldKinds(),
		Candidates:     normalized,
	})
	if err != nil {
		return nil, err
	}
	held := make(map[string]IdentityHold)
	for _, row := range rows {
		if hold, ok := identityHoldForDecision(row.Kind, row.Verdict.String, row.Anchor, row.FoldClass); ok {
			held[row.Candidate] = hold
		}
	}
	return held, nil
}

// IdentityHeldNamesAnyVersion is the stamp-agnostic hold read every guard uses: a refused fold gate or a
// standing base form withholds its candidate under any rule-set version, so a version bump cannot release
// a hold into retention, demotion, twin, compound or promotion paths. The decision of record per candidate
// and kind is the latest across stamps — a newer same-kind verdict supersedes an older refusal — and an
// operator separation keeps the pair cleared across all versions through the view's precedence. The detail
// is the same live anchor and fold-relation class IdentityHeldNames reports; unheld names are absent and
// empty input returns an empty map.
func IdentityHeldNamesAnyVersion(ctx context.Context, q *database.Queries, names []string) (map[string]IdentityHold, error) {
	normalized := distinctNames(names, textnorm.NormalizeTag)
	if len(normalized) == 0 {
		return map[string]IdentityHold{}, nil
	}

	rows, err := q.ListIdentityHeldNamesAnyVersion(ctx, database.ListIdentityHeldNamesAnyVersionParams{
		Kinds:      IdentityHoldKinds(),
		Candidates: normalized,
	})
	if err != nil {
		return nil, err
	}
	held := make(map[string]IdentityHold)
	for _, row := range rows {
		if hold, ok := identityHoldForDecision(row.Kind, row.Verdict.String, row.Anchor, row.FoldClass); ok {
			held[row.Candidate] = hold
		}
	}
	return held, nil
}

// LatestIdentityPairsForNames returns each named candidate's latest decided same-intent pair under the
// current rule set, read from both journal orientations because a name can be either side of the pair.
// Partner is the other label, Relation the recorded typed relation, and Canonical the winner label a
// same_concept canonical direction names — empty when the relation is not same_concept or the direction is
// a tie or absent. Mechanically resolved pairs record no relation and are omitted, as are names with no
// decided judged pair; an empty input returns an empty map.
func LatestIdentityPairsForNames(ctx context.Context, q *database.Queries, names []string) (map[string]IdentityPair, error) {
	normalized := distinctNames(names, textnorm.NormalizeTag)
	if len(normalized) == 0 {
		return map[string]IdentityPair{}, nil
	}

	rows, err := q.LatestSameIntentPairsForNames(ctx, database.LatestSameIntentPairsForNamesParams{
		RuleSetVersion: IdentityRuleSetVersion,
		Names:          normalized,
	})
	if err != nil {
		return nil, err
	}
	pairs := make(map[string]IdentityPair, len(rows))
	for _, row := range rows {
		if row.Relation == "" {
			continue
		}
		pair := IdentityPair{Partner: row.Other.String, Relation: types.TagRelation(row.Relation)}
		if pair.Relation == types.TagRelations.SameConcept {
			switch row.Canonical {
			case types.TagDirectionQuery:
				pair.Canonical = row.Candidate
			case types.TagDirectionTarget:
				pair.Canonical = row.Partner.String
			}
		}
		pairs[row.Name] = pair
	}
	return pairs, nil
}

// identityHoldForDecision resolves one identity decision of record into the review detail a hold carries:
// only a rejected fold gate or a standing base form beside a live anchor is a hold, and every other
// verdict leaves the candidate unheld.
func identityHoldForDecision(kind, verdict, anchor, foldClass string) (IdentityHold, bool) {
	if anchor == "" {
		return IdentityHold{}, false
	}
	refused := kind == IdentityKindFoldGate && verdict == IdentityVerdictRejected ||
		kind == IdentityKindBaseForm && verdict == IdentityVerdictStand
	if !refused {
		return IdentityHold{}, false
	}
	return IdentityHold{Anchor: anchor, FoldClass: foldClass}, true
}

// ProxyRelationalKeep reports whether a relational keep rests only on the promoted-parts proxy instead of
// the substrate's far-band reading. Such a hold is store-maturity pending — its parts are not all promoted
// yet — not a judgment the operator owes, so the review reads and the promotion gate both let it through;
// the store's own sweep re-disposes it once the parts promote. An unreadable reading reports no source, so
// malformed evidence never releases a compound.
func ProxyRelationalKeep(reason, readingSource string) bool {
	return reason == CompositionReasonRelationalKeep && readingSource == ReconstructibilitySourceProxy
}

// CompositionReview reads each named candidate's latest composition journal row under criteriaVersion once
// and returns both views the stored-compound sweep consults: the hold reasons keyed like
// CompositionHeldNames and the states keyed like CompositionStatesForNames. A caller needing both views pays
// one journal read instead of two. A proxy-based relational keep is absent from the hold view: it waits on
// store maturity, not on review.
func CompositionReview(ctx context.Context, q *database.Queries, names []string, criteriaVersion string) (map[string]string, map[string]CompositionState, error) {
	normalized := distinctNames(names, StoredName)
	if len(normalized) == 0 {
		return map[string]string{}, map[string]CompositionState{}, nil
	}

	rows, err := q.LatestCompositionReasonsForNames(ctx, database.LatestCompositionReasonsForNamesParams{
		DegradedReason:  CompositionReasonJudgeUnavailable,
		CriteriaVersion: criteriaVersion,
		Candidates:      normalized,
	})
	if err != nil {
		return nil, nil, err
	}
	held := make(map[string]string, len(rows))
	states := make(map[string]CompositionState, len(rows))
	for _, row := range rows {
		readingSource := ReadingSource(row.Reading)
		if compositionHolds(row.Reason) && !ProxyRelationalKeep(row.Reason, readingSource) {
			held[row.Candidate] = row.Reason
		}
		states[row.Candidate] = CompositionState{
			Disposition:   CompositionDisposition(row.Disposition),
			Decided:       row.Reason != CompositionReasonJudgeUnavailable,
			DecidedAt:     row.DecidedAt,
			Reason:        row.Reason,
			ReadingSource: readingSource,
		}
	}
	return held, states, nil
}

// CompositionHeldNames maps each held compound candidate to the reason its latest composition verdict
// withheld promotion: a deferred split, conflicts between the parts and compound passes, cross-sample
// disagreement, the combination-branch relational keep, or a degraded keep whose judge never answered
// (no promotion without a decision; docs/specs/tags/atomicity.md §3.5). Only rows carrying criteriaVersion
// count, so a criteria-version bump clears stale holds. Names are normalized to the store's name recipe
// (StoredName), matching the journal's keys and the sibling state read. It is one view of CompositionReview.
// Unheld candidates are absent from the result; empty input returns an empty map.
func CompositionHeldNames(ctx context.Context, q *database.Queries, names []string, criteriaVersion string) (map[string]string, error) {
	held, _, err := CompositionReview(ctx, q, names, criteriaVersion)
	return held, err
}

// CompositionState is one compound candidate's latest persisted composition state under a criteria
// version: the disposition, whether the row is a decision at all, when the current-version record first
// stood, and the reason and reading source the row recorded. Decided is false exactly for a degraded keep
// (judge_unavailable) — the compound pass never answered, so the row is evidence that judgment is still
// owed, not a verdict to replay. Reason and ReadingSource let a caller classify a decided keep without a
// second journal read: a decided keep under a decided-keep reason owns the dimension question, and a
// relational keep whose reading source is the promoted-parts proxy still waits on store maturity. DecidedAt
// is the earliest row under the criteria version that carries a decision, falling back to the first row for
// a degraded-only candidate, so re-emissions never refresh it and a criteria bump starts a fresh instant;
// retention reads it as the age of the decision.
type CompositionState struct {
	Disposition   CompositionDisposition
	Decided       bool
	DecidedAt     time.Time
	Reason        string
	ReadingSource string
}

// CompositionStatesForNames returns each named candidate's latest composition state under
// criteriaVersion: it is the version-filtered read the store-existing skip consults, so a compound is
// skipped as an application only when a decision actually exists, and a compound carrying no row or only
// a degraded keep stays a candidate for judgment. Names are normalized to the store's name recipe
// (StoredName), matching the journal's keys; it is one view of CompositionReview, and candidates without a
// row are absent from the result (empty input returns an empty map).
func CompositionStatesForNames(ctx context.Context, q *database.Queries, names []string, criteriaVersion string) (map[string]CompositionState, error) {
	_, states, err := CompositionReview(ctx, q, names, criteriaVersion)
	return states, err
}
