package admission_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"
	"unsafe"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

type resolveMockAdjudicator struct {
	adjudicateFn func(ctx context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error)
	identityFn   func(ctx context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error)
	relationFn   func(ctx context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error)
	called       int
	identityCall int
	relationCall int
}

func (m *resolveMockAdjudicator) Adjudicate(ctx context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
	m.called++
	if m.adjudicateFn != nil {
		return m.adjudicateFn(ctx, pairs)
	}
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagConflicts(context.Context, []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagPhraseFolds(context.Context, []analyzer.TagPhraseFoldCandidate) ([]analyzer.TagPhraseFoldResult, error) {
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagIdentity(ctx context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
	m.identityCall++
	if m.identityFn != nil {
		return m.identityFn(ctx, candidates)
	}
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagRelations(ctx context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
	m.relationCall++
	if m.relationFn != nil {
		return m.relationFn(ctx, candidates)
	}
	results := make([]analyzer.TagRelationResult, len(candidates))
	for i := range results {
		results[i] = analyzer.TagRelationResult{Index: i, Related: true}
	}
	return results, nil
}

func (m *resolveMockAdjudicator) JudgeTagParts(context.Context, []string) ([]analyzer.TagPartResult, error) {
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagCompounds(context.Context, []string) ([]analyzer.TagCompoundResult, error) {
	return nil, nil
}

func (m *resolveMockAdjudicator) JudgeTagTranslations(context.Context, []string) ([]analyzer.TagTranslationResult, error) {
	return nil, nil
}

func setUnexportedField(t *testing.T, target any, fieldName string, value any) {
	t.Helper()
	v := reflect.ValueOf(target).Elem().FieldByName(fieldName)
	if !v.IsValid() {
		t.Fatalf("field %q not found", fieldName)
	}
	newValue := reflect.ValueOf(value)
	if value == nil {
		newValue = reflect.Zero(v.Type())
	}
	reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem().Set(newValue)
}

func newIdentityResolver(t *testing.T, adjudicatorEnabled bool) (*admission.IdentityResolver, *database.Client, *resolveMockAdjudicator) {
	t.Helper()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	database.ResetTestDatabase(client.DB())
	if _, err := client.DB().ExecContext(context.Background(), "DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	logger := log.NewDiscardLogger()
	adj := &resolveMockAdjudicator{}

	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	if adjudicatorEnabled {
		setUnexportedField(t, runner, "tagAdjudicator", adj)
		setUnexportedField(t, runner, "tagLexicalGate", adj)
		setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
		setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")
	}

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{
				Enabled: adjudicatorEnabled,
				Timeout: 0,
				Llm:     config.LlmConfig{Model: "test-model"},
			},
		},
	}
	tagSvc := curation.NewTag(client, testutil.NewTestLogger(), testutil.NewMockEmbedder())

	resolver := admission.NewIdentityResolver(func() *config.Config { return cfg }, logger, client, tagSvc, runner)
	return resolver, client, adj
}

func seedPendingIdentityEvent(t *testing.T, client *database.Client, kind, candidate, partner string) {
	t.Helper()
	if _, err := client.Queries.InsertTagIdentityEvent(context.Background(), database.InsertTagIdentityEventParams{
		Kind:           kind,
		Candidate:      candidate,
		Partner:        sql.NullString{String: partner, Valid: partner != ""},
		Criteria:       []byte("{}"),
		RuleSetVersion: tags.IdentityRuleSetVersion,
	}); err != nil {
		t.Fatalf("seed pending identity event: %v", err)
	}
}

func pendingIdentityCount(t *testing.T, client *database.Client) int64 {
	t.Helper()
	count, err := client.Queries.CountPendingTagIdentityEvents(context.Background())
	testutil.AssertNoError(t, err, "count pending identity events")
	return count
}

func seedPendingRelationGate(t *testing.T, client *database.Client, candidate, anchor string) {
	t.Helper()
	if _, err := client.Queries.InsertTagIdentityEvent(context.Background(), database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindRelationGate,
		Candidate:      candidate,
		Criteria:       tags.RelationGateCriteriaRecord(anchor, tags.FoldProposalLemma, nil),
		RuleSetVersion: tags.RelationRuleSetVersion,
	}); err != nil {
		t.Fatalf("seed pending relation gate: %v", err)
	}
}

// TestResolvePending_RelationGateUnrelated pins the resolver's no-fold invariant: an unrelated gate verdict
// settles the proposal with no fold evidence and never wakes the fold judge, while the candidate keeps its
// own tag row.
func TestResolvePending_RelationGateUnrelated(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "buildings")
	seedPendingRelationGate(t, client, "buildings", "building")

	adj.relationFn = func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
		results := make([]analyzer.TagRelationResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagRelationResult{Index: i, Related: false}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 1, "gate row read")
	testutil.AssertEqual(t, report.Resolved, 1, "gate row resolved")
	testutil.AssertEqual(t, report.Gated, 1, "unrelated verdict counted as gated")
	testutil.AssertEqual(t, report.Folded, 0, "no fold applied")
	testutil.AssertEqual(t, adj.relationCall, 1, "one batched gate call")
	testutil.AssertEqual(t, adj.identityCall, 0, "the fold judge never runs for an unrelated proposal")

	if _, err := client.Queries.GetTagByName(ctx, "buildings"); err != nil {
		t.Errorf("the candidate keeps its own tag row: %v", err)
	}
	var verdict string
	err = client.DB().QueryRowContext(ctx,
		"SELECT verdict FROM tag_identity_event WHERE kind = $1 AND candidate = $2",
		tags.IdentityKindRelationGate, "buildings").Scan(&verdict)
	testutil.AssertNoError(t, err, "read the resolved gate verdict")
	testutil.AssertEqual(t, verdict, tags.IdentityVerdictUnrelated, "verdict persisted")

	var foldRows int
	err = client.DB().QueryRowContext(ctx,
		"SELECT count(*) FROM tag_identity_event WHERE candidate = $1 AND kind = $2",
		"buildings", tags.IdentityKindBaseForm).Scan(&foldRows)
	testutil.AssertNoError(t, err, "count fold rows")
	testutil.AssertEqual(t, foldRows, 0, "no fold evidence for an unrelated proposal")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

// TestResolvePending_RelationGateRelated pins the release path: a related verdict hands the candidate to the
// fold judge in the same pass, and a confirmed answer writes the three verdict rows and applies the fold.
func TestResolvePending_RelationGateRelated(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "buildings")
	seedPendingRelationGate(t, client, "buildings", "building")

	adj.relationFn = func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
		results := make([]analyzer.TagRelationResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagRelationResult{Index: i, Related: true}
		}
		return results, nil
	}
	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{
				Index:                   i,
				FoldToBase:              true,
				FoldPreservesDenotation: true,
				ConventionalForm:        true,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 1, "gate row read")
	testutil.AssertEqual(t, report.Resolved, 4, "gate row plus the three fold verdict rows")
	testutil.AssertEqual(t, report.Gated, 0, "a related verdict is not a gated proposal")
	testutil.AssertEqual(t, report.Folded, 1, "confirmed fold applied")
	testutil.AssertEqual(t, adj.relationCall, 1, "one batched gate call")
	testutil.AssertEqual(t, adj.identityCall, 1, "one batched fold-judge call")

	if _, err := client.Queries.GetTagByName(ctx, "buildings"); err == nil {
		t.Error("unreduced tag row must be gone after the fold")
	}
	if _, err := client.Queries.GetTagByName(ctx, "building"); err != nil {
		t.Errorf("folded tag missing: %v", err)
	}
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

func TestResolvePending_Fold(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "buildings")
	seedPendingIdentityEvent(t, client, tags.IdentityKindBaseForm, "buildings", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindFoldGate, "buildings", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindConventionalForm, "buildings", "")

	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{
				Index:                   i,
				FoldToBase:              true,
				FoldPreservesDenotation: true,
				ConventionalForm:        true,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 3, "pending rows read")
	testutil.AssertEqual(t, report.Resolved, 3, "criterion rows resolved")
	testutil.AssertEqual(t, report.Folded, 1, "confirmed fold applied")
	testutil.AssertEqual(t, report.Failed, 0, "no failures")
	testutil.AssertEqual(t, adj.identityCall, 1, "one batched judge call")

	if _, err := client.Queries.GetTagByName(ctx, "buildings"); err == nil {
		t.Error("unreduced tag row must be gone after the fold")
	}
	if _, err := client.Queries.GetTagByName(ctx, "building"); err != nil {
		t.Errorf("folded tag missing: %v", err)
	}
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

// TestMintSweepSkipsHeldNames documents the expected hold behavior of the mint sweep in entry-point form:
// a held provisional name must get no same-intent pair even when the knowledge base nominates one, because
// the resolver would otherwise alias away a name the other passes leave standing. The sweep itself lives in
// the reconcile package, whose sweeps_test.go pins the guard with seed and count.
func TestMintSweepSkipsHeldNames(t *testing.T) {
	t.Log("mint sweep hold guard: see TestMintSweepSkipsHeldProvisional in internal/tags/reconcile")
}

func TestResolvePending_SameIntentPair(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	candidateID := database.MustCreateTag(t, client.Queries, "colonization")
	database.MustCreateTag(t, client.Queries, "settler colonialism")
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "colonization", "settler colonialism")

	adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		results := make([]analyzer.TagVerdictResult, len(pairs))
		for i := range pairs {
			results[i] = analyzer.TagVerdictResult{
				Index:     i,
				Relation:  types.TagRelations.SameConcept,
				Canonical: types.TagDirectionQuery,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 1, "pending pair read")
	testutil.AssertEqual(t, report.Resolved, 1, "pair verdict recorded")
	testutil.AssertEqual(t, report.Aliased, 1, "loser aliased onto the winner")
	testutil.AssertEqual(t, adj.called, 1, "one adjudicator call")

	if _, err := client.Queries.GetTagByName(ctx, "settler colonialism"); err == nil {
		t.Error("loser tag row must be removed")
	}
	alias, err := client.Queries.GetTagAliasByName(ctx, "settler colonialism")
	testutil.AssertNoError(t, err, "loser name becomes an alias")
	testutil.AssertEqual(t, alias.CanonicalTagID, candidateID, "alias points at the winner")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

func TestResolvePending_SameConceptTieResolvesWithoutAlias(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "colonization")
	database.MustCreateTag(t, client.Queries, "settler colonialism")
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "colonization", "settler colonialism")

	adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		results := make([]analyzer.TagVerdictResult, len(pairs))
		for i := range pairs {
			results[i] = analyzer.TagVerdictResult{
				Index:     i,
				Relation:  types.TagRelations.SameConcept,
				Canonical: types.TagDirectionTie,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 1, "pending pair read")
	testutil.AssertEqual(t, report.Resolved, 1, "tie pair verdict recorded")
	testutil.AssertEqual(t, report.Aliased, 0, "a tie canonical creates no alias")
	testutil.AssertEqual(t, adj.called, 1, "one adjudicator call")

	for _, name := range []string{"colonization", "settler colonialism"} {
		if _, err := client.Queries.GetTagByName(ctx, name); err != nil {
			t.Errorf("tag row %q must stay live: %v", name, err)
		}
	}
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")

	rows, err := client.Queries.LatestTagIdentityEventsForCandidates(ctx, database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     []string{"colonization"},
	})
	testutil.AssertNoError(t, err, "read resolved identity rows")
	if len(rows) != 1 {
		t.Fatalf("resolved rows = %d, want 1", len(rows))
	}
	var criteria struct {
		Relation  string `json:"relation"`
		Canonical string `json:"canonical"`
	}
	if err := json.Unmarshal(rows[0].Criteria, &criteria); err != nil {
		t.Fatalf("unmarshal criteria: %v", err)
	}
	testutil.AssertEqual(t, criteria.Relation, string(types.TagRelations.SameConcept), "criteria record the relation")
	testutil.AssertEqual(t, criteria.Canonical, types.TagDirectionTie, "criteria record the tie canonical")
}

func TestResolvePending_UncertainStaysPending(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "colonization", "settler colonialism")

	adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		results := make([]analyzer.TagVerdictResult, len(pairs))
		for i := range pairs {
			results[i] = analyzer.TagVerdictResult{Index: i, Relation: types.TagRelations.Uncertain}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 1, "pending pair read")
	testutil.AssertEqual(t, report.Resolved, 0, "an abstention records no verdict")
	testutil.AssertEqual(t, report.Deferred, 1, "the abstention is deferred")
	testutil.AssertEqual(t, report.Aliased, 0, "no alias without a verdict")
	testutil.AssertEqual(t, report.Failed, 0, "an abstention is not a failure")
	testutil.AssertEqual(t, adj.called, 1, "one adjudicator call")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(1), "the row stays pending for the next pass")
}

func TestResolvePending_DeterministicVariantPair(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	orthographicWinner := database.MustCreateTag(t, client.Queries, "decolonisation")
	database.MustCreateTag(t, client.Queries, "decolonization")
	invertedWinner := database.MustCreateTag(t, client.Queries, "history military")
	database.MustCreateTag(t, client.Queries, "military history")
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "decolonisation", "decolonization")
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "military history", "history military")

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 2, "pending pairs read")
	testutil.AssertEqual(t, report.Resolved, 2, "pairs resolved without the judge")
	testutil.AssertEqual(t, report.Aliased, 2, "both losers aliased")
	testutil.AssertEqual(t, report.Failed, 0, "no failures")
	testutil.AssertEqual(t, adj.called, 0, "no adjudicator call")

	alias, err := client.Queries.GetTagAliasByName(ctx, "decolonization")
	testutil.AssertNoError(t, err, "orthographic loser becomes an alias")
	testutil.AssertEqual(t, alias.CanonicalTagID, orthographicWinner, "alias points at the lexicographically smaller name")

	alias, err = client.Queries.GetTagAliasByName(ctx, "military history")
	testutil.AssertNoError(t, err, "inverted loser becomes an alias")
	testutil.AssertEqual(t, alias.CanonicalTagID, invertedWinner, "alias points at the lexicographically smaller name")

	for _, loser := range []string{"decolonization", "military history"} {
		if _, err := client.Queries.GetTagByName(ctx, loser); err == nil {
			t.Errorf("loser tag %q must be removed", loser)
		}
	}

	rows, err := client.Queries.LatestTagIdentityEventsForCandidates(ctx, database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     []string{"decolonisation", "military history"},
	})
	testutil.AssertNoError(t, err, "read resolved identity rows")
	if len(rows) != 2 {
		t.Fatalf("resolved rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		var criteria struct {
			Deterministic string `json:"deterministic"`
		}
		if err := json.Unmarshal(row.Criteria, &criteria); err != nil {
			t.Fatalf("unmarshal criteria: %v", err)
		}
		if criteria.Deterministic == "" {
			t.Errorf("row %q -> %q criteria %s do not name the class", row.Candidate, row.Partner.String, row.Criteria)
		}
		if row.Model.String != "deterministic" {
			t.Errorf("row %q -> %q carries model %q, want the deterministic marker", row.Candidate, row.Partner.String, row.Model.String)
		}
	}
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

func TestResolvePending_PartialCandidateReply(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)

	for _, name := range []string{"buildings", "monuments"} {
		seedPendingIdentityEvent(t, client, tags.IdentityKindBaseForm, name, "")
		seedPendingIdentityEvent(t, client, tags.IdentityKindFoldGate, name, "")
		seedPendingIdentityEvent(t, client, tags.IdentityKindConventionalForm, name, "")
	}

	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{
				Index:                   i,
				FoldPreservesDenotation: true,
				ConventionalForm:        true,
			}
		}
		return results, &analyzer.IncompleteReplyError{Missing: []int{1}}
	}

	report, err := resolver.ResolvePending(context.Background(), 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 6, "pending rows read")
	testutil.AssertEqual(t, report.Resolved, 3, "the returned candidate's rows are resolved")
	testutil.AssertEqual(t, report.Deferred, 1, "the missing candidate is deferred")
	testutil.AssertEqual(t, report.Failed, 0, "a partial reply is not a failure")
	testutil.AssertEqual(t, adj.identityCall, 1, "an incomplete reply is not retried")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(3), "the missing candidate's rows stay pending")
}

func TestResolvePending_PartialPairReply(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)

	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "colonization", "settler colonialism")
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "buildings", "building")

	adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		results := make([]analyzer.TagVerdictResult, len(pairs))
		results[0] = analyzer.TagVerdictResult{Index: 0, Relation: types.TagRelations.NearSynonym}
		return results, &analyzer.IncompleteReplyError{Missing: []int{1}}
	}

	report, err := resolver.ResolvePending(context.Background(), 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 2, "pending pairs read")
	testutil.AssertEqual(t, report.Resolved, 1, "the returned pair's verdict is recorded")
	testutil.AssertEqual(t, report.Deferred, 1, "the missing pair is deferred")
	testutil.AssertEqual(t, report.Aliased, 0, "a variant verdict creates no alias")
	testutil.AssertEqual(t, report.Failed, 0, "a partial reply is not a failure")
	testutil.AssertEqual(t, adj.called, 1, "an incomplete reply is not retried")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(1), "the missing pair stays pending")
}

func TestResolvePending_AdjudicatorDisabled(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, false)
	seedPendingIdentityEvent(t, client, tags.IdentityKindSameIntent, "colonization", "settler colonialism")

	report, err := resolver.ResolvePending(context.Background(), 100)
	testutil.AssertNoError(t, err, "resolve pending with the adjudicator off")
	testutil.AssertEqual(t, report.Pending, 1, "pending reported")
	testutil.AssertEqual(t, report.Resolved, 0, "nothing resolved")
	testutil.AssertEqual(t, report.Aliased, 0, "no disposition applied")
	testutil.AssertEqual(t, adj.called, 0, "no adjudication call")
	testutil.AssertEqual(t, adj.identityCall, 0, "no judge call")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(1), "evidence stays pending for the next run")
}

func TestResolvePending_DerivationalFoldOntoStoreNoun(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "political")
	// the noun comes from seed-tags.sql, which every reset reloads;
	// creating it again would collide with the seeded row
	storeNoun, err := client.Queries.GetTagByName(ctx, "politics")
	testutil.AssertNoError(t, err, "seeded store noun politics")
	politicsID := storeNoun.ID
	seedPendingIdentityEvent(t, client, tags.IdentityKindBaseForm, "political", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindFoldGate, "political", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindConventionalForm, "political", "")

	var seen []analyzer.TagIdentityCandidate
	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		seen = append(seen, candidates...)
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{
				Index:                   i,
				FoldToBase:              true,
				FoldPreservesDenotation: true,
				ConventionalForm:        true,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Pending, 3, "pending rows read")
	testutil.AssertEqual(t, report.Resolved, 3, "criterion rows resolved")
	testutil.AssertEqual(t, report.Folded, 1, "derivational fold applied")
	testutil.AssertEqual(t, report.Failed, 0, "no failures")

	// one proposal feeds the judge input, the stored criteria and the apply
	// site, so every consumer must see the same store noun
	if len(seen) != 1 {
		t.Fatalf("judge candidates = %d, want 1", len(seen))
	}
	testutil.AssertEqual(t, seen[0].Term, "political", "the pending adjective reaches the judge")
	testutil.AssertEqual(t, seen[0].ProposedFold, "politics", "the store noun is the proposed fold the judge decides")

	rows, err := client.Queries.LatestTagIdentityEventsForCandidates(ctx, database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     []string{"political"},
	})
	testutil.AssertNoError(t, err, "read resolved identity rows")
	if len(rows) != 3 {
		t.Fatalf("resolved rows = %d, want 3", len(rows))
	}
	var criteria struct {
		ProposedFold string `json:"proposed_fold"`
	}
	if err := json.Unmarshal(rows[0].Criteria, &criteria); err != nil {
		t.Fatalf("unmarshal criteria: %v", err)
	}
	testutil.AssertEqual(t, criteria.ProposedFold, "politics", "stored criteria carry the same proposal")

	if _, err := client.Queries.GetTagByName(ctx, "political"); err == nil {
		t.Error("unreduced adjective row must be gone after the fold")
	}
	if _, err := client.Queries.GetTagByName(ctx, "politics"); err != nil {
		t.Errorf("store noun missing: %v", err)
	}
	alias, err := client.Queries.GetTagAliasByName(ctx, "political")
	testutil.AssertNoError(t, err, "adjective name becomes an alias of the noun")
	testutil.AssertEqual(t, alias.CanonicalTagID, politicsID, "alias points at the store noun")
	testutil.AssertEqual(t, pendingIdentityCount(t, client), int64(0), "no pending rows left")
}

func TestResolvePending_FoldTargetDeleted(t *testing.T) {
	resolver, client, adj := newIdentityResolver(t, true)
	ctx := context.Background()

	database.MustCreateTag(t, client.Queries, "buildings")
	seedPendingIdentityEvent(t, client, tags.IdentityKindBaseForm, "buildings", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindFoldGate, "buildings", "")
	seedPendingIdentityEvent(t, client, tags.IdentityKindConventionalForm, "buildings", "")
	if err := client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
		Name: "building",
		Kind: curation.DeletedTagKindBlocked,
	}); err != nil {
		t.Fatalf("seed deleted fold target: %v", err)
	}

	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{
				Index:                   i,
				FoldToBase:              true,
				FoldPreservesDenotation: true,
				ConventionalForm:        true,
			}
		}
		return results, nil
	}

	report, err := resolver.ResolvePending(ctx, 100)
	testutil.AssertNoError(t, err, "resolve pending")
	testutil.AssertEqual(t, report.Resolved, 3, "criterion rows still resolved")
	testutil.AssertEqual(t, report.Folded, 0, "deleted target is not resurrected")

	if _, err := client.Queries.GetTagByName(ctx, "buildings"); err != nil {
		t.Errorf("unreduced tag must survive: %v", err)
	}
	if _, err := client.Queries.GetTagByName(ctx, "building"); err == nil {
		t.Error("deleted fold target must stay deleted")
	}
}
