package admission

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/kb"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

// TestKBPairTargetsOrdersExactBeforeSimilar pins the nomination order the birth path and the reconcile mint
// sweep share: exact store neighbours come before similar ones, ties break by descending weight, absent names
// drop out, and a name attested twice nominates once.
func TestKBPairTargetsOrdersExactBeforeSimilar(t *testing.T) {
	two := 2.0
	one := 1.0
	edges := []kb.TypedEdge{
		{Family: kb.FamilySimilar, Weight: &two, ToLemmas: []string{"Beryllium"}},
		{Family: kb.FamilySimilar, Weight: &one, ToLemmas: []string{"beryllium"}},
		{Family: kb.FamilyExact, ToLemmas: []string{"lithium"}},
		{Family: kb.FamilyExact, ToLemmas: []string{"ghost"}},
	}
	storeNames := map[string]string{"beryllium": "beryllium", "lithium": "lithium"}

	got := KBPairTargets(edges, storeNames, 10)
	want := []string{"lithium", "beryllium"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("KBPairTargets = %v, want %v", got, want)
	}

	capped := KBPairTargets(edges, storeNames, 1)
	if !reflect.DeepEqual(capped, []string{"lithium"}) {
		t.Fatalf("KBPairTargets(limit 1) = %v, want [lithium]", capped)
	}
}

func TestPlanIdentity_LogsPendingPairs(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	var buf bytes.Buffer
	logger := log.NewLoggerWithWriter(&buf)

	adj := &mockAdjudicator{
		adjudicateFn: func(_ context.Context, _ []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			return nil, context.DeadlineExceeded
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagMatcher:     config.TagMatcherConfig{Timeout: 0},
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	ranked := []matcher.RankResult{mkRanked("social democracy", 0.81)}
	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"democratic socialism"},
		Ranked:  ranked,
		DBNames: map[string]struct{}{"social democracy": {}},
	}, "")

	out := buf.String()
	if !strings.Contains(out, "defer \"democratic socialism\" vs \"social democracy\" to review") {
		t.Errorf("expected pending-pair log, got:\n%s", out)
	}
	pending := 0
	for _, row := range plan.Evidence {
		if row.Kind == tags.IdentityKindSameIntent && row.Verdict == "" {
			pending++
		}
	}
	adjAssertEqual(t, pending, 1, "pending evidence rows")
	adjAssertEqual(t, plan.Registrations[0].Provisional, true, "candidate stays provisional")
}

func TestPlanIdentity_SameConceptTieRecordsWithoutFold(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	var buf bytes.Buffer
	logger := log.NewLoggerWithWriter(&buf)
	adj := &mockAdjudicator{
		relationFn: func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
			results := make([]analyzer.TagRelationResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagRelationResult{Index: i, Related: true}
			}
			return results, nil
		},
		identityFn: func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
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
		},
		adjudicateFn: func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			results := make([]analyzer.TagVerdictResult, len(pairs))
			for i := range pairs {
				results[i] = analyzer.TagVerdictResult{
					Index:     i,
					Relation:  types.TagRelations.SameConcept,
					Canonical: types.TagDirectionTie,
				}
			}
			return results, nil
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagMatcher:     config.TagMatcherConfig{Timeout: 0},
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	ranked := []matcher.RankResult{mkRanked("social democracy", 0.81)}
	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"democratic socialism"},
		Ranked:  ranked,
		DBNames: map[string]struct{}{"social democracy": {}},
	}, "")

	adjAssertEqual(t, len(plan.Aliases), 0, "a tie canonical creates no alias")
	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Name, "democratic socialism", "the tie pair keeps its own name")
	adjAssertEqual(t, reg.Provisional, false, "a decided-but-unfolded pair registers live")
	adjAssertEqual(t, len(plan.Aliases), 0, "no alias without a separating canonical")

	sameIntent := 0
	for _, row := range plan.Evidence {
		if row.Kind != tags.IdentityKindSameIntent || row.Verdict != "" {
			continue
		}
		sameIntent++
	}
	adjAssertEqual(t, sameIntent, 0, "a decided pair mints no pending same-intent row")

	rows, err := q.LatestTagIdentityEventsForCandidates(context.Background(), database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     []string{"democratic socialism"},
	})
	testutil.AssertNoError(t, err, "read recorded same-intent rows")
	recorded := 0
	for _, row := range rows {
		if row.Kind != tags.IdentityKindSameIntent || !row.Partner.Valid || row.Partner.String != "social democracy" {
			continue
		}
		recorded++
		adjAssertEqual(t, row.Verdict.String, "same", "the tie still records a same verdict")
		var identityCriteria struct {
			Relation  string `json:"relation"`
			Canonical string `json:"canonical"`
		}
		if err := json.Unmarshal(row.Criteria, &identityCriteria); err != nil {
			t.Fatalf("unmarshal same-intent criteria: %v", err)
		}
		adjAssertEqual(t, identityCriteria.Relation, "same_concept", "criteria record the relation")
		adjAssertEqual(t, identityCriteria.Canonical, "tie", "criteria record the tie canonical")
	}
	adjAssertEqual(t, recorded, 1, "the decided pair lands one row in the cache")

	if out := buf.String(); !strings.Contains(out, "fold deferred") {
		t.Errorf("expected fold-deferral log line, got:\n%s", out)
	}
}

func countPlanIdentityVerdicts(t *testing.T, q *database.Queries, candidate, partner string) int {
	t.Helper()
	rows, err := q.LatestTagIdentityEventsForCandidates(context.Background(), database.LatestTagIdentityEventsForCandidatesParams{
		RuleSetVersion: tags.IdentityRuleSetVersion,
		Candidates:     []string{candidate},
	})
	if err != nil {
		t.Fatalf("count identity verdicts: %v", err)
	}
	n := 0
	for _, row := range rows {
		if row.Kind == tags.IdentityKindSameIntent && row.Partner.Valid && row.Partner.String == partner && row.Verdict.Valid {
			n++
		}
	}
	return n
}

func TestPlanIdentity_FoldStaysPendingWithoutJudge(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	logger := log.NewDiscardLogger()
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")

	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Name, "buildings", "unreduced name registers")
	adjAssertEqual(t, reg.Provisional, true, "an unanswered gate registers provisionally")
	adjAssertEqual(t, len(plan.Aliases), 0, "no alias without a verdict")

	kinds := map[string]int{}
	for _, row := range plan.Evidence {
		if row.Verdict != "" {
			t.Errorf("evidence[%s] carries verdict %q; the gate is unresolved", row.Kind, row.Verdict)
		}
		kinds[row.Kind]++
	}
	for _, kind := range []string{tags.IdentityKindRelationGate} {
		adjAssertEqual(t, kinds[kind], 1, "pending criterion row "+kind)
	}
}

func TestPlanIdentity_JudgeFailureWarns(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	var buf bytes.Buffer
	logger := log.NewLoggerWithWriter(&buf)
	adj := &mockAdjudicator{
		identityFn: func(context.Context, []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
			return nil, context.DeadlineExceeded
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")

	adjAssertEqual(t, len(plan.Registrations), 1, "registration minted")
	adjAssertEqual(t, plan.Registrations[0].Provisional, true, "a failed judge call leaves the fold provisional")
	out := buf.String()
	if !strings.Contains(out, "<4>WARN") {
		t.Errorf("expected a WARN level line, got:\n%s", out)
	}
	if !strings.Contains(out, `judge failed for ["buildings"]`) {
		t.Errorf("expected the WARN to name the judge's batch, got:\n%s", out)
	}
}

func TestPlanIdentity_StoreExactAppliesOntoExistingRow(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	logger := log.NewDiscardLogger()
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0}},
	})

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	outs, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"united states"},
		DBNames: map[string]struct{}{"united states": {}},
	}, "")

	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Disposition, tags.DispositionApply, "store-exact emission applies")
	// the writer resolves an Apply through its Name; an empty Name would
	// classify the registration as Invalid and unlink the document
	adjAssertEqual(t, reg.Name, "united states", "apply carries the emitted name")
	adjAssertEqual(t, reg.Resolved, "united states", "apply resolves onto its own row")
	adjAssertEqual(t, len(plan.Evidence), 0, "store-exact emission mints no identity evidence")
	if len(outs) != 1 || outs[0] != "united states" {
		t.Errorf("outputs = %v, want [united states]", outs)
	}
	adjAssertEqual(t, OutputByInput(plan)["united states"], "united states", "plan output mapping")
}

func TestPlanIdentity_ConfirmedFoldAppliesWithoutPendingRows(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	// verdicts are cached by rule set, so a row left by another test would
	// answer this run without the judge and mask the applied-fold path
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	var buf bytes.Buffer
	logger := log.NewLoggerWithWriter(&buf)
	adj := &mockAdjudicator{
		identityFn: func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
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
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0}},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"railways"},
		DBNames: map[string]struct{}{},
	}, "")

	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Name, "railway", "confirmed fold registers the base name")
	adjAssertEqual(t, reg.Provisional, false, "a decided fold-birth is not provisional")

	wantVerdicts := map[string]string{
		tags.IdentityKindRelationGate:     tags.IdentityVerdictRelated,
		tags.IdentityKindBaseForm:         tags.IdentityVerdictFold,
		tags.IdentityKindFoldGate:         tags.IdentityVerdictConfirmed,
		tags.IdentityKindConventionalForm: tags.IdentityVerdictStands,
	}
	for _, row := range plan.Evidence {
		adjAssertEqual(t, row.Candidate, "railways", "evidence rides on the pre-fold name")
		want, ok := wantVerdicts[row.Kind]
		if !ok {
			t.Errorf("unexpected evidence kind %q", row.Kind)
			continue
		}
		adjAssertEqual(t, row.Verdict, want, "verdict for "+row.Kind)
	}
	adjAssertEqual(t, len(plan.Evidence), len(wantVerdicts), "a decided fold records the gate and its three verdicts")

	if out := buf.String(); !strings.Contains(out, `fold applied "railways" -> "railway"`) {
		t.Errorf("expected applied-fold log line, got:\n%s", out)
	}
}

// TestPlanIdentity_GateUnrelatedDropsFold pins the routing contract: an unrelated gate verdict journals its
// own row under the gate stamp, mints no fold evidence, and keeps the fold judge out of the call, so a junk
// proposal never reaches the state that can hold the tag.
func TestPlanIdentity_GateUnrelatedDropsFold(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	logger := log.NewDiscardLogger()
	adj := &mockAdjudicator{
		relationFn: func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
			results := make([]analyzer.TagRelationResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagRelationResult{Index: i, Related: false}
			}
			return results, nil
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")

	adjAssertEqual(t, len(plan.Registrations), 1, "registration minted")
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Name, "buildings", "the candidate registers under its own name")
	adjAssertEqual(t, reg.Provisional, false, "an unrelated pair settles as an ordinary registration")
	adjAssertEqual(t, adj.relationCall, 1, "one batched gate call")
	adjAssertEqual(t, adj.identityCall, 0, "the fold judge never sees an unrelated proposal")

	kinds := map[string]int{}
	var gateRow *tags.EvidenceRow
	for i := range plan.Evidence {
		kinds[plan.Evidence[i].Kind]++
		if plan.Evidence[i].Kind == tags.IdentityKindRelationGate {
			gateRow = &plan.Evidence[i]
		}
	}
	adjAssertEqual(t, kinds[tags.IdentityKindRelationGate], 1, "the gate verdict is journaled")
	adjAssertEqual(t, kinds[tags.IdentityKindBaseForm], 0, "no base-form evidence for an unrelated proposal")
	adjAssertEqual(t, kinds[tags.IdentityKindFoldGate], 0, "no fold-gate evidence for an unrelated proposal")
	adjAssertEqual(t, kinds[tags.IdentityKindConventionalForm], 0, "no conventional-form evidence for an unrelated proposal")
	if gateRow == nil {
		t.Fatal("the gate row must be journaled with the plan")
	}
	adjAssertEqual(t, gateRow.Verdict, tags.IdentityVerdictUnrelated, "gate verdict recorded")
	adjAssertEqual(t, gateRow.RuleSetVersion, tags.RelationRuleSetVersion, "gate rows carry the gate stamp")
	var criteria map[string]any
	if err := json.Unmarshal(gateRow.Criteria, &criteria); err != nil {
		t.Fatalf("gate criteria: %v", err)
	}
	adjAssertEqual(t, criteria["proposed_fold"], "building", "the judged proposal is the anchor")
}

// TestPlanIdentity_CachedGateUnrelatedSkipsJudge pins the cache contract: a persisted unrelated verdict for
// the same candidate and anchor drops the proposal with no judge call at all, and mints no new evidence.
func TestPlanIdentity_CachedGateUnrelatedSkipsJudge(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}
	if _, err := q.InsertTagIdentityEvent(context.Background(), database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindRelationGate,
		Candidate:      "buildings",
		Criteria:       tags.RelationGateCriteriaRecord("building", tags.FoldProposalLemma, nil),
		Verdict:        sql.NullString{String: tags.IdentityVerdictUnrelated, Valid: true},
		Model:          sql.NullString{String: "seeded-model", Valid: true},
		RuleSetVersion: tags.RelationRuleSetVersion,
	}); err != nil {
		t.Fatalf("seed resolved gate row: %v", err)
	}

	logger := log.NewDiscardLogger()
	adj := &mockAdjudicator{
		relationFn: func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
			results := make([]analyzer.TagRelationResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagRelationResult{Index: i, Related: true}
			}
			return results, nil
		},
		identityFn: func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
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
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")

	adjAssertEqual(t, adj.relationCall, 0, "a matching cached verdict needs no gate call")
	adjAssertEqual(t, adj.identityCall, 0, "the fold judge stays out for a cached unrelated verdict")
	adjAssertEqual(t, len(plan.Evidence), 0, "a cached verdict mints no new evidence")
	adjAssertEqual(t, len(plan.Registrations), 1, "registration minted")
	adjAssertEqual(t, plan.Registrations[0].Name, "buildings", "the candidate registers under its own name")
	adjAssertEqual(t, plan.Registrations[0].Provisional, false, "a cached unrelated verdict is settled")
}

// TestPlanIdentity_CachedGateAnchorMismatchRejudges pins the anchor check on the cache: a verdict answering
// a proposal the store no longer makes must be re-judged instead of silently applied to the new anchor.
func TestPlanIdentity_CachedGateAnchorMismatchRejudges(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}
	if _, err := q.InsertTagIdentityEvent(context.Background(), database.InsertTagIdentityEventParams{
		Kind:           tags.IdentityKindRelationGate,
		Candidate:      "buildings",
		Criteria:       tags.RelationGateCriteriaRecord("edifice", tags.FoldProposalLemma, nil),
		Verdict:        sql.NullString{String: tags.IdentityVerdictUnrelated, Valid: true},
		Model:          sql.NullString{String: "seeded-model", Valid: true},
		RuleSetVersion: tags.RelationRuleSetVersion,
	}); err != nil {
		t.Fatalf("seed resolved gate row: %v", err)
	}

	logger := log.NewDiscardLogger()
	adj := &mockAdjudicator{
		relationFn: func(_ context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
			results := make([]analyzer.TagRelationResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagRelationResult{Index: i, Related: false}
			}
			return results, nil
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")

	adjAssertEqual(t, adj.relationCall, 1, "a proposal answering a different anchor is judged again")
	adjAssertEqual(t, adj.identityCall, 0, "the fold judge stays out for the re-judged unrelated verdict")

	kinds := map[string]int{}
	for _, row := range plan.Evidence {
		kinds[row.Kind]++
	}
	adjAssertEqual(t, kinds[tags.IdentityKindRelationGate], 1, "the re-judged verdict is journaled")
	adjAssertEqual(t, kinds[tags.IdentityKindBaseForm], 0, "no fold evidence survives the mismatch")
}

func TestPlanIdentity_DerivationalFoldResolvesOntoStoreNoun(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DELETE FROM tag_identity_event"); err != nil {
		t.Fatalf("clear tag_identity_event: %v", err)
	}

	var buf bytes.Buffer
	logger := log.NewLoggerWithWriter(&buf)
	var seen []analyzer.TagIdentityCandidate
	adj := &mockAdjudicator{
		identityFn: func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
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
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0}},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"political"},
		DBNames: map[string]struct{}{"politics": {}},
	}, "")

	// the proposal is what the judge decides: it must arrive as the fold
	// for the adjective, not be recomputed later at each consumer
	if len(seen) != 1 {
		t.Fatalf("judge candidates = %d, want 1", len(seen))
	}
	adjAssertEqual(t, seen[0].Term, "political", "the adjective reaches the judge")
	adjAssertEqual(t, seen[0].ProposedFold, "politics", "the store noun is the proposed fold the judge decides")

	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Disposition, tags.DispositionApply, "a confirmed store-anchored fold applies, never a twin birth")
	adjAssertEqual(t, reg.Resolved, "politics", "the fold resolves onto the store noun")

	if out := buf.String(); !strings.Contains(out, `fold applied "political" -> "politics"`) {
		t.Errorf("expected applied-fold log line, got:\n%s", out)
	}
}

func mkRanked(candTag string, sim float64) matcher.RankResult {
	return matcher.RankResult{
		Candidates: []matcher.Candidate{{Tag: candTag, Similarity: sim}},
	}
}

type mockAdjudicator struct {
	adjudicateFn    func(ctx context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error)
	identityFn      func(ctx context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error)
	relationFn      func(ctx context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error)
	partFn          func(ctx context.Context, values []string) ([]analyzer.TagPartResult, error)
	compoundFn      func(ctx context.Context, candidates []string) ([]analyzer.TagCompoundResult, error)
	conflictFn      func(ctx context.Context, candidates []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error)
	qualityFn       func(ctx context.Context, text string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error)
	translationFn   func(ctx context.Context, values []string) ([]analyzer.TagTranslationResult, error)
	phraseFoldFn    func(ctx context.Context, candidates []analyzer.TagPhraseFoldCandidate) ([]analyzer.TagPhraseFoldResult, error)
	called          int
	identityCall    int
	relationCall    int
	partCall        int
	compoundCall    int
	conflictCall    int
	qualityCall     int
	translationCall int
	phraseFoldCall  int
}

func (m *mockAdjudicator) Adjudicate(ctx context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
	m.called++
	if m.adjudicateFn != nil {
		return m.adjudicateFn(ctx, pairs)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagParts(ctx context.Context, values []string) ([]analyzer.TagPartResult, error) {
	m.partCall++
	if m.partFn != nil {
		return m.partFn(ctx, values)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagCompounds(ctx context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
	m.compoundCall++
	if m.compoundFn != nil {
		return m.compoundFn(ctx, candidates)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagConflicts(ctx context.Context, candidates []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
	m.conflictCall++
	if m.conflictFn != nil {
		return m.conflictFn(ctx, candidates)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagQuality(ctx context.Context, text string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
	m.qualityCall++
	if m.qualityFn != nil {
		return m.qualityFn(ctx, text, candidates)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagIdentity(ctx context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
	m.identityCall++
	if m.identityFn != nil {
		return m.identityFn(ctx, candidates)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagRelations(ctx context.Context, candidates []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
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

func (m *mockAdjudicator) JudgeTagTranslations(ctx context.Context, values []string) ([]analyzer.TagTranslationResult, error) {
	m.translationCall++
	if m.translationFn != nil {
		return m.translationFn(ctx, values)
	}
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagAudit(context.Context, string, []analyzer.TagAuditCandidate) ([]analyzer.TagAuditResult, error) {
	return nil, nil
}

func (m *mockAdjudicator) JudgeTagPhraseFolds(ctx context.Context, candidates []analyzer.TagPhraseFoldCandidate) ([]analyzer.TagPhraseFoldResult, error) {
	m.phraseFoldCall++
	if m.phraseFoldFn != nil {
		return m.phraseFoldFn(ctx, candidates)
	}
	return nil, nil
}

type mockTagMatcher struct {
	rankFn func(ctx context.Context, docId string, queries []string) ([]matcher.RankResult, error)
}

func (m *mockTagMatcher) Match(_ context.Context, _, _ string) ([]matcher.Candidate, error) {
	return nil, nil
}

func (m *mockTagMatcher) Rank(ctx context.Context, docId string, queries []string) ([]matcher.RankResult, error) {
	if m.rankFn != nil {
		return m.rankFn(ctx, docId, queries)
	}
	return make([]matcher.RankResult, len(queries)), nil
}

func (m *mockTagMatcher) Close()       {}
func (m *mockTagMatcher) Name() string { return "mock-matcher" }

func setUnexportedField(t *testing.T, target any, fieldName string, value any) {
	t.Helper()
	v := reflect.ValueOf(target).Elem().FieldByName(fieldName)
	if !v.IsValid() {
		t.Fatalf("field %q not found", fieldName)
	}
	newValue := reflect.ValueOf(value)
	if value == nil {
		// reflect.ValueOf(nil) is invalid, so clearing an interface or pointer field needs its zero value
		newValue = reflect.Zero(v.Type())
	}
	reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem().Set(newValue)
}

func newTestAdjudicator(t *testing.T) (*Adjudicator, *database.Queries, *mockAdjudicator) {
	t.Helper()
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	adj := &mockAdjudicator{}
	matcher := &mockTagMatcher{}

	logger := log.NewDiscardLogger()
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagMatcher:     config.TagMatcherConfig{Timeout: 0},
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0},
		},
	})
	setUnexportedField(t, runner, "tagAdjudicator", adj)
	setUnexportedField(t, runner, "tagLexicalGate", adj)
	setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")
	setUnexportedField(t, runner, "tagMatcher", matcher)

	a := &Adjudicator{
		queries: q,
		runner:  runner,
		logger:  logger,
	}
	return a, q, adj
}

func createTestDocForAdjudication(t *testing.T, q *database.Queries) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := q.CreateDocument(ctx, database.CreateDocumentParams{
		DocumentID:     "adj-test-doc",
		Title:          "adj-test.pdf",
		Md5Checksum:    "adj-md5",
		Sha512Checksum: "adj-sha512",
		OriginalType:   "application/pdf",
		FileSize:       100,
		OriginalPath:   "/tmp/adj-orig.pdf",
		StoragePath:    "/tmp/adj-storage.pdf",
		PageCount:      1,
		WordCount:      5,
		CharCount:      30,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("create test document: %v", err)
	}
	return id
}

func adjAssertEqual(t *testing.T, got, want any, msg string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", msg, got, want)
	}
}

func TestAdjudicateIdentityPairs(t *testing.T) {
	insertIdentityVerdict := func(t *testing.T, q *database.Queries, candidate, partner, verdict, canonical string) {
		t.Helper()
		criteria := []byte("{}")
		if canonical != "" {
			criteria = []byte(`{"relation":"same_concept","canonical":"` + canonical + `"}`)
		}
		if _, err := q.InsertTagIdentityEvent(context.Background(), database.InsertTagIdentityEventParams{
			Kind:           tags.IdentityKindSameIntent,
			Candidate:      candidate,
			Partner:        sql.NullString{String: partner, Valid: true},
			Criteria:       criteria,
			Verdict:        sql.NullString{String: verdict, Valid: true},
			Model:          sql.NullString{String: "cached-model", Valid: true},
			RuleSetVersion: tags.IdentityRuleSetVersion,
		}); err != nil {
			t.Fatalf("seed identity verdict: %v", err)
		}
	}
	countIdentityVerdicts := func(t *testing.T, q *database.Queries, candidate, partner string) int {
		t.Helper()
		rows, err := q.LatestTagIdentityEventsForCandidates(context.Background(), database.LatestTagIdentityEventsForCandidatesParams{
			RuleSetVersion: tags.IdentityRuleSetVersion,
			Candidates:     []string{candidate},
		})
		if err != nil {
			t.Fatalf("count identity verdicts: %v", err)
		}
		n := 0
		for _, row := range rows {
			if row.Kind == tags.IdentityKindSameIntent && row.Partner.Valid && row.Partner.String == partner && row.Verdict.Valid {
				n++
			}
		}
		return n
	}
	t.Run("cached verdict applies without LLM call", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		insertIdentityVerdict(t, q, "democratic socialism", "social democracy", "same", "target")

		p := &identityPair{query: "democratic socialism", target: "social democracy"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")

		adjAssertEqual(t, adj.called, 0, "adjudicator call count")
		adjAssertEqual(t, p.decided, true, "pair decided")
		adjAssertEqual(t, string(p.verdict), "same", "cached verdict")
		adjAssertEqual(t, p.canonical, "target", "cached canonical")
	})

	t.Run("fresh same verdict is recorded", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			results := make([]analyzer.TagVerdictResult, len(pairs))
			for i := range pairs {
				results[i] = analyzer.TagVerdictResult{Index: i, Relation: types.TagRelations.SameConcept, Canonical: types.TagDirectionQuery}
			}
			return results, nil
		}

		p := &identityPair{query: "democratic socialism", target: "social democracy"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")

		adjAssertEqual(t, adj.called, 1, "adjudicator call count")
		adjAssertEqual(t, p.decided, true, "pair decided")
		adjAssertEqual(t, p.canonical, types.TagDirectionQuery, "canonical recorded")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "democratic socialism", "social democracy"), 1, "cached verdict rows")
	})

	t.Run("fresh variant verdict is recorded", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			results := make([]analyzer.TagVerdictResult, len(pairs))
			for i := range pairs {
				results[i] = analyzer.TagVerdictResult{Index: i, Relation: types.TagRelations.NearSynonym}
			}
			return results, nil
		}

		p := &identityPair{query: "democratic socialism", target: "social democracy"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")

		adjAssertEqual(t, p.decided, true, "pair decided")
		adjAssertEqual(t, string(p.verdict), "variant", "variant recorded")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "democratic socialism", "social democracy"), 1, "cached verdict rows")
	})

	t.Run("adjudicator error leaves the pair pending", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		adj.adjudicateFn = func(_ context.Context, _ []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			return nil, context.DeadlineExceeded
		}

		p := &identityPair{query: "democratic socialism", target: "social democracy"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")

		adjAssertEqual(t, p.decided, false, "pair stays undecided")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "democratic socialism", "social democracy"), 0, "no cached verdict rows")
	})

	t.Run("uncertain abstention leaves the pair pending", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			results := make([]analyzer.TagVerdictResult, len(pairs))
			for i := range pairs {
				results[i] = analyzer.TagVerdictResult{Index: i, Relation: types.TagRelations.Uncertain}
			}
			return results, nil
		}

		p := &identityPair{query: "democratic socialism", target: "social democracy"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")

		adjAssertEqual(t, p.decided, false, "an abstention decides nothing")
		adjAssertEqual(t, adj.called, 1, "one adjudicator call")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "democratic socialism", "social democracy"), 0, "no verdict recorded for an abstention")
	})

	t.Run("partial reply salvages the decided pair", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		adj.adjudicateFn = func(_ context.Context, pairs []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
			results := make([]analyzer.TagVerdictResult, len(pairs))
			results[0] = analyzer.TagVerdictResult{Index: 0, Relation: types.TagRelations.SameConcept, Canonical: types.TagDirectionQuery}
			return results, &analyzer.IncompleteReplyError{Missing: []int{1}}
		}

		decided := &identityPair{query: "democratic socialism", target: "social democracy"}
		missing := &identityPair{query: "urban planning", target: "city planning"}
		a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{decided, missing}, "")

		adjAssertEqual(t, adj.called, 1, "an incomplete reply is not retried")
		adjAssertEqual(t, decided.decided, true, "the returned pair is decided")
		adjAssertEqual(t, string(decided.verdict), "same", "the salvaged verdict")
		adjAssertEqual(t, missing.decided, false, "the missing pair stays undecided")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "democratic socialism", "social democracy"), 1, "the salvaged verdict is recorded")
		adjAssertEqual(t, countIdentityVerdicts(t, q, "urban planning", "city planning"), 0, "no verdict row for the missing pair")
	})

	t.Run("deterministic variant resolves with no judge call", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		ctx := context.Background()

		p := &identityPair{query: "decolonisation", target: "decolonization"}
		a.adjudicateIdentityPairs(ctx, 0, []*identityPair{p}, "")

		adjAssertEqual(t, adj.called, 0, "adjudicator call count")
		adjAssertEqual(t, p.decided, true, "pair decided")
		adjAssertEqual(t, string(p.verdict), "same", "mechanical verdict")
		adjAssertEqual(t, p.canonical, "", "empty canonical hands the pair to the M4 tie-break")
		adjAssertEqual(t, p.variantClass, "orthographic", "class recorded on the pair")
		adjAssertEqual(t, p.model, "deterministic", "the deterministic marker names the producer")

		rows, err := q.LatestTagIdentityEventsForCandidates(ctx, database.LatestTagIdentityEventsForCandidatesParams{
			RuleSetVersion: tags.IdentityRuleSetVersion,
			Candidates:     []string{p.query},
		})
		if err != nil {
			t.Fatalf("read identity events: %v", err)
		}
		recorded := 0
		for _, row := range rows {
			if row.Kind != tags.IdentityKindSameIntent || !row.Partner.Valid || row.Partner.String != p.target || !row.Verdict.Valid {
				continue
			}
			recorded++
			var criteria struct {
				Deterministic string `json:"deterministic"`
			}
			if err := json.Unmarshal(row.Criteria, &criteria); err != nil {
				t.Fatalf("unmarshal criteria: %v", err)
			}
			adjAssertEqual(t, criteria.Deterministic, "orthographic", "the recorded event names the class")
			adjAssertEqual(t, row.Model.String, "deterministic", "the recorded event carries the deterministic marker")
		}
		adjAssertEqual(t, recorded, 1, "recorded same-intent events")
	})
}

func TestWriteVerdictEvent_ConflictReReadsStoredVerdict(t *testing.T) {
	a, q, _ := newTestAdjudicator(t)
	docID := createTestDocForAdjudication(t, q)

	_, err := q.InsertTagVerdictEvent(context.Background(), database.InsertTagVerdictEventParams{
		DocumentID:    docID,
		Query:         "democratic socialism",
		Target:        "social democracy",
		Sim:           0.81,
		Verdict:       types.TagVerdicts.Variant,
		VerdictModel:  sql.NullString{String: "other-model", Valid: true},
		PolicyVersion: tags.PolicyVersion,
		Fresh:         true,
	})
	if err != nil {
		t.Fatalf("seed fresh verdict: %v", err)
	}

	bp := &bandPair{}
	bp.verdict = types.TagVerdicts.Same
	bp.model = "test-model"

	a.writeVerdictEvent(context.Background(), docID, tags.PolicyDecision{
		Query:  "democratic socialism",
		Target: "social democracy",
		Sim:    0.81,
	}, bp, "")

	adjAssertEqual(t, string(bp.verdict), "variant", "stored verdict wins over conflicting fresh insert")
	adjAssertEqual(t, bp.cached, true, "pair marked as cache-applied")
	adjAssertEqual(t, bp.model, "other-model", "stored model recorded")
}

func TestTagQualityEvent_InsertAndCacheRead(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	ctx := context.Background()

	docID, err := q.CreateDocument(ctx, database.CreateDocumentParams{
		DocumentID:     "tq-test-doc",
		Title:          "tq-test.pdf",
		Md5Checksum:    "tq-md5",
		Sha512Checksum: "tq-sha512",
		OriginalType:   "application/pdf",
		FileSize:       100,
		OriginalPath:   "/tmp/tq-orig.pdf",
		StoragePath:    "/tmp/tq-storage.pdf",
		PageCount:      1,
		WordCount:      5,
		CharCount:      30,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("create test document: %v", err)
	}

	criteria := json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`)

	n, err := q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       "quantum physics",
		Criteria:      criteria,
		Pass:          true,
		Outcome:       sql.NullString{String: "admit", Valid: true},
		VerdictModel:  sql.NullString{String: "judge-model", Valid: true},
		PolicyVersion: "v1",
		Fresh:         true,
	})
	if err != nil {
		t.Fatalf("insert fresh: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 row inserted, got %d", n)
	}

	n, err = q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       "quantum physics",
		Criteria:      criteria,
		Pass:          false,
		VerdictModel:  sql.NullString{String: "other-model", Valid: true},
		PolicyVersion: "v1",
		Fresh:         true,
	})
	if err != nil {
		t.Fatalf("insert duplicate: %v", err)
	}
	if n != 0 {
		t.Errorf("expected 0 rows on conflict, got %d", n)
	}

	rows, err := q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: "v1",
		TagNames:      []string{"quantum physics", "absent name"},
	})
	if err != nil {
		t.Fatalf("cache read: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 cached row, got %d", len(rows))
	}
	if rows[0].TagName != "quantum physics" {
		t.Errorf("expected tag_name=quantum physics, got %q", rows[0].TagName)
	}
	if !rows[0].Pass {
		t.Error("expected pass=true from cached row")
	}
	if rows[0].Outcome.String != "admit" || !rows[0].Outcome.Valid {
		t.Errorf("expected outcome=admit from cached row, got %+v", rows[0].Outcome)
	}
	if rows[0].VerdictModel.String != "judge-model" {
		t.Errorf("expected model=judge-model, got %q", rows[0].VerdictModel.String)
	}

	n, err = q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    docID,
		TagName:       "quantum physics",
		Criteria:      criteria,
		Pass:          true,
		VerdictModel:  sql.NullString{String: "judge-model", Valid: true},
		PolicyVersion: "v1",
		Fresh:         false,
	})
	if err != nil {
		t.Fatalf("insert cache-applied: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 row for cache-applied, got %d", n)
	}

	rows, err = q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
		PolicyVersion: "v1",
		TagNames:      []string{"quantum physics"},
	})
	if err != nil {
		t.Fatalf("cache read after cache-applied: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if !rows[0].VerdictModel.Valid || rows[0].VerdictModel.String != "judge-model" {
		t.Errorf("expected the cached verdict's model on the latest row, got %q", rows[0].VerdictModel.String)
	}
	if rows[0].Outcome.Valid {
		t.Errorf("expected NULL outcome for the cache-applied row, got %q", rows[0].Outcome.String)
	}
}

func TestTagQualityEvent_JournalsCacheAppliedRowsPerDocument(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	ctx := context.Background()

	createDoc := func(name string) int64 {
		docID, err := q.CreateDocument(ctx, database.CreateDocumentParams{
			DocumentID:     name,
			Title:          name + ".pdf",
			Md5Checksum:    name + "-md5",
			Sha512Checksum: name + "-sha512",
			OriginalType:   "application/pdf",
			FileSize:       100,
			OriginalPath:   "/tmp/" + name + "-orig.pdf",
			StoragePath:    "/tmp/" + name + "-storage.pdf",
			PageCount:      1,
			WordCount:      5,
			CharCount:      30,
			Language:       "eng",
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return docID
	}
	doc1, doc2, doc3 := createDoc("tq-journal-doc1"), createDoc("tq-journal-doc2"), createDoc("tq-journal-doc3")

	criteria := json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`)

	n, err := q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
		DocumentID:    doc1,
		TagName:       "journal name",
		Criteria:      criteria,
		Pass:          true,
		Outcome:       sql.NullString{String: "admit", Valid: true},
		VerdictModel:  sql.NullString{String: "judge-model", Valid: true},
		PolicyVersion: "v1",
		Fresh:         true,
	})
	if err != nil {
		t.Fatalf("insert fresh: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 fresh row, got %d", n)
	}

	// each cache application journals its own per-document row: the copies are non-fresh and never hit
	// the one-fresh-row index
	for _, docID := range []int64{doc2, doc3} {
		n, err := q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       "journal name",
			Criteria:      criteria,
			Pass:          true,
			VerdictModel:  sql.NullString{String: "judge-model", Valid: true},
			PolicyVersion: "v1",
			Fresh:         false,
		})
		if err != nil {
			t.Fatalf("insert cache-applied for doc %d: %v", docID, err)
		}
		if n != 1 {
			t.Errorf("expected 1 cache-applied row for doc %d, got %d", docID, n)
		}
	}

	var fresh, applied int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tag_quality_event WHERE tag_name = $1 AND fresh", "journal name").Scan(&fresh); err != nil {
		t.Fatalf("count fresh rows: %v", err)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tag_quality_event WHERE tag_name = $1 AND NOT fresh", "journal name").Scan(&applied); err != nil {
		t.Fatalf("count cache-applied rows: %v", err)
	}
	if fresh != 1 || applied != 2 {
		t.Errorf("fresh = %d, cache-applied = %d, want 1 fresh row and one journal row per applying document", fresh, applied)
	}
}

func TestTagQualityEvent_RejectsModellessWrite(t *testing.T) {
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })

	ctx := context.Background()

	docID, err := q.CreateDocument(ctx, database.CreateDocumentParams{
		DocumentID:     "tq-guard-doc",
		Title:          "tq-guard.pdf",
		Md5Checksum:    "tq-guard-md5",
		Sha512Checksum: "tq-guard-sha512",
		OriginalType:   "application/pdf",
		FileSize:       100,
		OriginalPath:   "/tmp/tq-guard-orig.pdf",
		StoragePath:    "/tmp/tq-guard-storage.pdf",
		PageCount:      1,
		WordCount:      5,
		CharCount:      30,
		Language:       "eng",
	})
	if err != nil {
		t.Fatalf("create test document: %v", err)
	}

	criteria := json.RawMessage(`{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`)

	var buf bytes.Buffer
	a := &Adjudicator{queries: q, logger: log.NewLoggerWithWriter(&buf)}

	pass, stored, model := a.writeTagQualityEvent(ctx, docID, "guard name", criteria, true, "admit", "", true, "")
	if !pass {
		t.Errorf("pass = %t, want the caller's pass unchanged", pass)
	}
	if string(stored) != string(criteria) {
		t.Errorf("criteria = %s, want the caller's criteria unchanged", stored)
	}
	if model != "" {
		t.Errorf("model = %q, want the caller's model unchanged", model)
	}
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tag_quality_event WHERE tag_name = $1", "guard name").Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 0 {
		t.Errorf("rows = %d, want none: a judged verdict without a model is not written", n)
	}
	if !strings.Contains(buf.String(), "verdict write rejected") {
		t.Errorf("log = %q, want the empty-model rejection", buf.String())
	}
}

func TestDecisionFromStored(t *testing.T) {
	rubric := func(subject, dimension, atomic, deferJudge bool) json.RawMessage {
		return json.RawMessage(`{"subject_matter":` + boolJSON(subject) +
			`,"dimension":` + boolJSON(dimension) +
			`,"person_class":"not_person"` +
			`,"atomic":` + boolJSON(atomic) +
			`,"not_form_genre":true` +
			`,"defer":` + boolJSON(deferJudge) + `}`)
	}
	legacy := json.RawMessage(`{"subject_matter":true,"standard_term":true,"person_class":"not_person","appropriately_broad":true}`)

	cases := []struct {
		name       string
		criteria   json.RawMessage
		pass       bool
		features   tags.AdmissionFeatures
		want       tags.AdmissionOutcome
		wantReason string
	}{
		{"rubric with no failures admits whatever pass says", rubric(true, true, true, false), false, tags.AdmissionFeatures{}, tags.AdmissionAdmit, tags.ReasonAdmitted},
		{"one failing rubric answer defers whatever pass says", rubric(true, false, true, false), true, tags.AdmissionFeatures{}, tags.AdmissionDefer, tags.ReasonSingleSignal},
		{"two failing rubric answers reject as no_dimension", rubric(false, false, true, false), true, tags.AdmissionFeatures{}, tags.AdmissionReject, tags.ReasonNoDimension},
		{"stored abstention defers", rubric(true, true, true, true), false, tags.AdmissionFeatures{}, tags.AdmissionDefer, tags.ReasonJudgeDefer},
		{"caller deterministic signal joins the rubric", rubric(true, true, true, false), false, tags.AdmissionFeatures{CategoryOther: true}, tags.AdmissionDefer, tags.ReasonSingleSignal},
		{"caller deterministic signals alone defer the rubric", rubric(true, true, true, false), false, tags.AdmissionFeatures{CategoryOther: true, NoAnchor: true}, tags.AdmissionDefer, tags.ReasonDeterministicOnly},
		{"legacy rubric maps pass to admit", legacy, true, tags.AdmissionFeatures{}, tags.AdmissionAdmit, reasonLegacyPass},
		{"legacy rubric maps pass to reject", legacy, false, tags.AdmissionFeatures{}, tags.AdmissionReject, reasonLegacyReject},
		{"malformed criteria map pass to reject", json.RawMessage("not json"), false, tags.AdmissionFeatures{}, tags.AdmissionReject, reasonLegacyReject},
		{"empty criteria map pass to admit", json.RawMessage(""), true, tags.AdmissionFeatures{}, tags.AdmissionAdmit, reasonLegacyPass},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecisionFromStored(tc.criteria, tc.pass, tc.features)
			adjAssertEqual(t, got.Outcome, tc.want, "outcome")
			adjAssertEqual(t, got.Reason, tc.wantReason, "reason")
		})
	}
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestApplyTagQuality(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		results := make([]analyzer.TagQualityResult, len(candidates))
		for i, c := range candidates {
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				Dimension:     true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        true,
				NotFormGenre:  true,
			}
			if c.Term == "phase conjugation" {
				results[i].SubjectMatter = false
				results[i].Dimension = false
			}
		}
		return results, nil
	}
	adj.partFn = func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
		results := make([]analyzer.TagPartResult, len(values))
		for i, v := range values {
			results[i] = analyzer.TagPartResult{Index: i, Dimensional: v != "phase conjugation"}
		}
		return results, nil
	}
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "quality-doc")
	noStore := map[string]struct{}{}

	qualityRow := func(t *testing.T, name string) database.LatestTagQualityEventsForNamesRow {
		t.Helper()
		rows, err := q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      []string{name},
		})
		if err != nil {
			t.Fatalf("read quality row: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("quality rows for %q = %d, want 1", name, len(rows))
		}
		return rows[0]
	}

	t.Run("admitted novel tag is kept with an admit decision and a recorded outcome", func(t *testing.T) {
		analysis := &tools.ContentAnalysisResult{
			Tags:       []string{"wave mechanics"},
			TagDetails: []analyzer.TagDetail{{Term: "wave mechanics", Category: analyzer.TagCategoryTopic}},
		}
		kept, decisions, _ := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: noStore, ReducedText: "text", DocID: docID}, "")

		adjAssertEqual(t, len(kept), 1, "kept tags")
		adjAssertEqual(t, kept[0], "wave mechanics", "kept name")
		adjAssertEqual(t, decisions["wave mechanics"].Outcome, tags.AdmissionAdmit, "decision outcome")
		adjAssertEqual(t, decisions["wave mechanics"].Reason, tags.ReasonAdmitted, "decision reason")

		row := qualityRow(t, "wave mechanics")
		adjAssertEqual(t, row.Pass, true, "recorded pass")
		adjAssertEqual(t, row.Outcome.String, "admit", "recorded outcome")
		adjAssertEqual(t, row.VerdictModel.String, "judge-model", "recorded model")
	})

	t.Run("corroborated judge failure drops the tag and records the rejection", func(t *testing.T) {
		analysis := &tools.ContentAnalysisResult{
			Tags:       []string{"phase conjugation"},
			TagDetails: []analyzer.TagDetail{{Term: "phase conjugation", Category: analyzer.TagCategoryTopic}},
		}
		kept, decisions, _ := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: noStore, ReducedText: "text", DocID: docID}, "")

		adjAssertEqual(t, len(kept), 0, "rejected tag is dropped")
		if _, ok := decisions["phase conjugation"]; ok {
			t.Errorf("rejected names must not carry a decision: %+v", decisions["phase conjugation"])
		}

		row := qualityRow(t, "phase conjugation")
		adjAssertEqual(t, row.Pass, false, "recorded pass")
		adjAssertEqual(t, row.Outcome.String, "reject", "recorded outcome")
	})

	t.Run("a lone deterministic signal defers instead of dropping", func(t *testing.T) {
		analysis := &tools.ContentAnalysisResult{
			Tags:       []string{"spin lattice"},
			TagDetails: []analyzer.TagDetail{{Term: "spin lattice", Category: analyzer.TagCategoryOther}},
		}
		kept, decisions, _ := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: noStore, ReducedText: "text", DocID: docID}, "")

		adjAssertEqual(t, len(kept), 1, "gray-band tag is kept")
		adjAssertEqual(t, decisions["spin lattice"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, decisions["spin lattice"].Reason, tags.ReasonSingleSignal, "decision reason")

		row := qualityRow(t, "spin lattice")
		adjAssertEqual(t, row.Pass, false, "recorded pass")
		adjAssertEqual(t, row.Outcome.String, "defer", "recorded outcome")
	})

	t.Run("cached rejection drops the tag without a judge call", func(t *testing.T) {
		a2, q2, adj2 := newTestAdjudicator(t)
		setUnexportedField(t, a2.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a2.runner, "tagQualityJudge", adj2)
		if _, err := q2.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       "cached candidate",
			Criteria:      json.RawMessage(`{"subject_matter":false,"dimension":false,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`),
			Pass:          false,
			Outcome:       sql.NullString{String: "reject", Valid: true},
			VerdictModel:  sql.NullString{String: "seed-model", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		}); err != nil {
			t.Fatalf("seed cached rejection: %v", err)
		}

		analysis := &tools.ContentAnalysisResult{
			Tags:       []string{"cached candidate"},
			TagDetails: []analyzer.TagDetail{{Term: "cached candidate", Category: analyzer.TagCategoryTopic}},
		}
		kept, decisions, _ := a2.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: noStore, ReducedText: "text", DocID: docID}, "")

		adjAssertEqual(t, len(kept), 0, "cached rejection is applied")
		adjAssertEqual(t, len(decisions), 0, "no decision for a dropped name")
		adjAssertEqual(t, adj2.qualityCall, 0, "the cache answers without a judge call")
	})

	t.Run("judge unavailable keeps the tag with a defer decision and no row", func(t *testing.T) {
		a2, q2, _ := newTestAdjudicator(t)
		analysis := &tools.ContentAnalysisResult{
			Tags:       []string{"tunneling effect"},
			TagDetails: []analyzer.TagDetail{{Term: "tunneling effect", Category: analyzer.TagCategoryTopic}},
		}
		kept, decisions, _ := a2.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: noStore, ReducedText: "text", DocID: docID}, "")

		adjAssertEqual(t, len(kept), 1, "tag survives a judge outage")
		adjAssertEqual(t, decisions["tunneling effect"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, decisions["tunneling effect"].Reason, reasonJudgeUnavailable, "decision reason")

		rows, err := q2.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      []string{"tunneling effect"},
		})
		if err != nil {
			t.Fatalf("read quality rows: %v", err)
		}
		adjAssertEqual(t, len(rows), 0, "no verdict row without a verdict")
	})
}

// TestApplyTagQuality_CompositionKept pins the owned-row stamp: a compound the split gate decided to keep
// whole admits on the composition decision while the parts verdict is missing — the parts store is never
// built or read, the judge's abstention owns nothing, and the row carries composition_keep with no
// dimension key. A non-owned compound with the same missing verdict still defers.
func TestApplyTagQuality_CompositionKept(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		results := make([]analyzer.TagQualityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        true,
				NotFormGenre:  true,
			}
		}
		return results, nil
	}
	missingPart := func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
		results := make([]analyzer.TagPartResult, len(values))
		for i := range values {
			results[i] = analyzer.TagPartResult{Index: i, Defer: true}
		}
		return results, nil
	}
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "owned-quality-doc")
	noStore := map[string]struct{}{}

	analysis := func(name string) *tools.ContentAnalysisResult {
		return &tools.ContentAnalysisResult{
			Tags:       []string{name},
			TagDetails: []analyzer.TagDetail{{Term: name, Category: analyzer.TagCategoryTopic}},
		}
	}

	t.Run("an owned name admits without a parts verdict or a parts judge call", func(t *testing.T) {
		a2, q2, adj2 := newTestAdjudicator(t)
		setUnexportedField(t, a2.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a2.runner, "tagQualityJudge", adj2)
		adj2.qualityFn = adj.qualityFn
		adj2.partFn = missingPart
		kept, decisions, err := a2.ApplyTagQuality(ctx, TagQualityInput{
			Analysis:        analysis("quartz widget"),
			DBNames:         noStore,
			ReducedText:     "text",
			DocID:           docID,
			CompositionKept: map[string]struct{}{"quartz widget": {}},
		}, "")
		if err != nil {
			t.Fatalf("ApplyTagQuality: %v", err)
		}
		adjAssertEqual(t, len(kept), 1, "the owned compound is kept")
		adjAssertEqual(t, decisions["quartz widget"].Outcome, tags.AdmissionAdmit, "decision outcome")
		adjAssertEqual(t, adj2.partCall, 0, "the parts store is never built or read for an owned name")

		rows, err := q2.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      []string{"quartz widget"},
		})
		if err != nil {
			t.Fatalf("read quality rows: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("quality rows = %d, want the stamped owned row", len(rows))
		}
		var criteria analyzer.TagQualityCriteria
		if err := json.Unmarshal(rows[0].Criteria, &criteria); err != nil {
			t.Fatalf("unmarshal owned criteria: %v", err)
		}
		if criteria.CompositionKept == nil || !*criteria.CompositionKept {
			t.Errorf("owned criteria = %s, want composition_keep true", rows[0].Criteria)
		}
		if criteria.Dimension != nil {
			t.Errorf("owned criteria = %s, want no dimension key", rows[0].Criteria)
		}
	})

	t.Run("the same missing verdict still defers without composition ownership", func(t *testing.T) {
		a2, _, adj2 := newTestAdjudicator(t)
		setUnexportedField(t, a2.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a2.runner, "tagQualityJudge", adj2)
		adj2.qualityFn = adj.qualityFn
		adj2.partFn = missingPart
		kept, decisions, err := a2.ApplyTagQuality(ctx, TagQualityInput{
			Analysis:    analysis("opal widget"),
			DBNames:     noStore,
			ReducedText: "text",
			DocID:       docID,
		}, "")
		if err != nil {
			t.Fatalf("ApplyTagQuality: %v", err)
		}
		adjAssertEqual(t, len(kept), 1, "the undecided tag is kept provisional")
		adjAssertEqual(t, decisions["opal widget"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, adj2.partCall, 1, "the non-owned name reads the parts store")
	})
}

func TestApplyTagQuality_JudgeFailureWarns(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	var buf bytes.Buffer
	a.logger = log.NewLoggerWithWriter(&buf)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(context.Context, string, []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		return nil, context.DeadlineExceeded
	}
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "quality-warn-doc")

	analysis := &tools.ContentAnalysisResult{
		Tags:       []string{"resonance tunneling"},
		TagDetails: []analyzer.TagDetail{{Term: "resonance tunneling", Category: analyzer.TagCategoryTopic}},
	}
	kept, decisions, _ := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}, "")

	adjAssertEqual(t, len(kept), 1, "the tag survives the failed judge call")
	adjAssertEqual(t, decisions["resonance tunneling"].Outcome, tags.AdmissionDefer, "decision outcome")
	adjAssertEqual(t, decisions["resonance tunneling"].Reason, reasonJudgeUnavailable, "decision reason")
	adjAssertEqual(t, adj.qualityCall, 1, "context errors are not retried")
	out := buf.String()
	if !strings.Contains(out, "<4>WARN") {
		t.Errorf("expected a WARN level line, got:\n%s", out)
	}
	if !strings.Contains(out, `judge failed for ["resonance tunneling"]`) {
		t.Errorf("expected the WARN to name the judge's candidates, got:\n%s", out)
	}
}

func TestApplyTagQuality_PartialSalvage(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	var buf bytes.Buffer
	a.logger = log.NewLoggerWithWriter(&buf)
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		results := make([]analyzer.TagQualityResult, len(candidates))
		missing := -1
		for i, c := range candidates {
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				Dimension:     true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        true,
				NotFormGenre:  true,
			}
			switch c.Term {
			case "salvage reject":
				results[i].SubjectMatter = false
				results[i].Dimension = false
			case "salvage missing":
				missing = i
			}
		}
		return results, &analyzer.IncompleteReplyError{Missing: []int{missing}}
	}
	adj.partFn = func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
		results := make([]analyzer.TagPartResult, len(values))
		for i, v := range values {
			results[i] = analyzer.TagPartResult{Index: i, Dimensional: v != "salvage reject"}
		}
		return results, nil
	}
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "salvage-doc")

	analysis := &tools.ContentAnalysisResult{
		Tags: []string{"salvage kept", "salvage reject", "salvage missing"},
		TagDetails: []analyzer.TagDetail{
			{Term: "salvage kept", Category: analyzer.TagCategoryTopic},
			{Term: "salvage reject", Category: analyzer.TagCategoryTopic},
			{Term: "salvage missing", Category: analyzer.TagCategoryTopic},
		},
	}
	kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}, "")

	if err != nil {
		t.Fatalf("ApplyTagQuality() error = %v", err)
	}
	adjAssertEqual(t, adj.qualityCall, 1, "an incomplete reply is not retried")
	if want := []string{"salvage kept", "salvage missing"}; !reflect.DeepEqual(kept, want) {
		t.Errorf("kept = %v, want %v (the rejected entry dropped, the missing one deferred)", kept, want)
	}
	adjAssertEqual(t, decisions["salvage kept"].Outcome, tags.AdmissionAdmit, "salvaged entry is decided")
	if _, ok := decisions["salvage reject"]; ok {
		t.Errorf("a salvaged rejection drops the name without a decision, got %+v", decisions["salvage reject"])
	}
	adjAssertEqual(t, decisions["salvage missing"].Outcome, tags.AdmissionDefer, "missing entry defers")
	adjAssertEqual(t, decisions["salvage missing"].Reason, reasonJudgeUnavailable, "missing entry defer reason")

	rowsFor := func(name string) []database.LatestTagQualityEventsForNamesRow {
		t.Helper()
		rows, err := q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      []string{name},
		})
		if err != nil {
			t.Fatalf("read quality rows for %q: %v", name, err)
		}
		return rows
	}
	adjAssertEqual(t, len(rowsFor("salvage kept")), 1, "the salvaged verdict row is written and cached")
	adjAssertEqual(t, len(rowsFor("salvage reject")), 1, "the salvaged rejection is written")
	adjAssertEqual(t, len(rowsFor("salvage missing")), 0, "the deferred entry carries no row")

	out := buf.String()
	if !strings.Contains(out, "<4>WARN") {
		t.Errorf("expected a WARN level line, got:\n%s", out)
	}
	if !strings.Contains(out, "partial judge reply") || !strings.Contains(out, "salvage missing") {
		t.Errorf("expected the WARN to name the partial classes and the deferred entry, got:\n%s", out)
	}
}

func TestApplyTagQuality_KBInjected(t *testing.T) {
	setKBAdjudicator := func(t *testing.T, a *Adjudicator, adj *mockAdjudicator) {
		t.Helper()
		setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a.runner, "tagQualityJudge", adj)
		adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
			results := make([]analyzer.TagQualityResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagQualityResult{
					Index:         i,
					SubjectMatter: false,
					Dimension:     false,
					PersonClass:   types.PersonClassNotPerson,
					Atomic:        true,
					NotFormGenre:  true,
				}
			}
			return results, nil
		}
		adj.partFn = func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
			results := make([]analyzer.TagPartResult, len(values))
			for i := range values {
				results[i] = analyzer.TagPartResult{Index: i, Dimensional: true}
			}
			return results, nil
		}
	}

	// setKBAdjudicatorJudgeOnly leaves HasTagAdjudicator false so stampDimension
	// sees no parts verdict: it isolates the judge-only configuration without
	// rebuilding the runner wiring.
	setKBAdjudicatorJudgeOnly := func(t *testing.T, a *Adjudicator, adj *mockAdjudicator) {
		t.Helper()
		setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a.runner, "tagQualityJudge", adj)
		setUnexportedField(t, a.runner, "tagAdjudicator", nil)
		adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
			results := make([]analyzer.TagQualityResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagQualityResult{
					Index:         i,
					SubjectMatter: false,
					Dimension:     false,
					PersonClass:   types.PersonClassNotPerson,
					Atomic:        true,
					NotFormGenre:  true,
				}
			}
			return results, nil
		}
	}

	readQualityRows := func(t *testing.T, q *database.Queries, ctx context.Context, name string) []database.LatestTagQualityEventsForNamesRow {
		t.Helper()
		rows, err := q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
			PolicyVersion: analyzer.TagQualityVersion,
			TagNames:      []string{name},
		})
		if err != nil {
			t.Fatalf("read quality rows for %q: %v", name, err)
		}
		return rows
	}

	kbInput := func(analysis *tools.ContentAnalysisResult, docID int64, names ...string) TagQualityInput {
		in := TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}
		if len(names) > 0 {
			in.KBInjected = make(map[string]struct{}, len(names))
			for _, name := range names {
				in.KBInjected[name] = struct{}{}
			}
		}
		return in
	}

	novelAnalysis := func(name string) *tools.ContentAnalysisResult {
		return &tools.ContentAnalysisResult{
			Tags:       []string{name},
			TagDetails: []analyzer.TagDetail{{Term: name, Category: analyzer.TagCategoryTopic}},
		}
	}

	t.Run("a kb nomination marked not a subject matter is dropped without a decision", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setKBAdjudicator(t, a, adj)
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-drop-doc")

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("kb container"), docID, "kb container"), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 0, "the kb candidate is dropped")
		if _, ok := decisions["kb container"]; ok {
			t.Errorf("a dropped name must not carry a decision, got %+v", decisions["kb container"])
		}

		rows := readQualityRows(t, q, ctx, "kb container")
		adjAssertEqual(t, len(rows), 0, "no verdict row is recorded")
	})

	t.Run("the same verdict without kb lineage defers for review", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setKBAdjudicator(t, a, adj)
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-twin-doc")

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("emission container"), docID), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 1, "the analyzer emission survives the gray band")
		adjAssertEqual(t, decisions["emission container"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, decisions["emission container"].Reason, tags.ReasonSingleSignal, "decision reason")

		rows := readQualityRows(t, q, ctx, "emission container")
		adjAssertEqual(t, len(rows), 1, "one verdict row is recorded")
		adjAssertEqual(t, rows[0].Outcome.String, "defer", "recorded outcome")
	})

	t.Run("a kb nomination the judge abstains on stays deferred", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setKBAdjudicator(t, a, adj)
		adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
			results := make([]analyzer.TagQualityResult, len(candidates))
			for i := range candidates {
				results[i] = analyzer.TagQualityResult{
					Index:         i,
					SubjectMatter: false,
					Dimension:     false,
					PersonClass:   types.PersonClassNotPerson,
					Atomic:        true,
					NotFormGenre:  true,
					Defer:         true,
				}
			}
			return results, nil
		}
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-abstain-doc")

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("kb mystery"), docID, "kb mystery"), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 1, "the abstained kb candidate is held for review")
		adjAssertEqual(t, decisions["kb mystery"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, decisions["kb mystery"].Reason, tags.ReasonJudgeDefer, "decision reason")
	})

	t.Run("a kb nomination with an abstained parts verdict is retired", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setKBAdjudicator(t, a, adj)
		adj.partFn = func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
			results := make([]analyzer.TagPartResult, len(values))
			for i := range values {
				results[i] = analyzer.TagPartResult{Index: i, Defer: true}
			}
			return results, nil
		}
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-parts-abstain-doc")

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("kb abstained parts"), docID, "kb abstained parts"), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 0, "a parts abstention does not block the kb retire")
		if _, ok := decisions["kb abstained parts"]; ok {
			t.Errorf("a retired name must not carry a decision")
		}

		rows := readQualityRows(t, q, ctx, "kb abstained parts")
		adjAssertEqual(t, len(rows), 0, "the retire records no verdict row")
	})

	t.Run("a kb nomination without a tag adjudicator is retired", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setKBAdjudicatorJudgeOnly(t, a, adj)
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-no-adjudicator-doc")

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("kb no adjudicator"), docID, "kb no adjudicator"), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 0, "the absence of parts evidence does not block the kb retire")
		if _, ok := decisions["kb no adjudicator"]; ok {
			t.Errorf("a retired name must not carry a decision")
		}

		rows := readQualityRows(t, q, ctx, "kb no adjudicator")
		adjAssertEqual(t, len(rows), 0, "the retire records no verdict row")
	})

	t.Run("a cached not-subject verdict drops a kb nomination without a judge call", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a.runner, "tagQualityJudge", adj)
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "kb-cached-doc")
		if _, err := q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       "kb cached container",
			Criteria:      json.RawMessage(`{"subject_matter":false,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`),
			Pass:          false,
			Outcome:       sql.NullString{String: "defer", Valid: true},
			VerdictModel:  sql.NullString{String: "seed-model", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		}); err != nil {
			t.Fatalf("seed cached verdict: %v", err)
		}

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("kb cached container"), docID, "kb cached container"), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 0, "the cached not-subject verdict drops the kb nomination")
		if _, ok := decisions["kb cached container"]; ok {
			t.Errorf("a dropped name must not carry a decision, got %+v", decisions["kb cached container"])
		}
		adjAssertEqual(t, adj.qualityCall, 0, "the cache answers without a judge call")

		rows := readQualityRows(t, q, ctx, "kb cached container")
		adjAssertEqual(t, len(rows), 0, "the cached evidence is deleted with the retire")
	})

	t.Run("the same cached verdict without kb lineage defers for review", func(t *testing.T) {
		a, q, adj := newTestAdjudicator(t)
		setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
		setUnexportedField(t, a.runner, "tagQualityJudge", adj)
		ctx := context.Background()
		docID, _ := database.CreateTestDocument(t, q, "cached-twin-doc")
		if _, err := q.InsertTagQualityEvent(ctx, database.InsertTagQualityEventParams{
			DocumentID:    docID,
			TagName:       "cached emission container",
			Criteria:      json.RawMessage(`{"subject_matter":false,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true,"defer":false}`),
			Pass:          false,
			Outcome:       sql.NullString{String: "defer", Valid: true},
			VerdictModel:  sql.NullString{String: "seed-model", Valid: true},
			PolicyVersion: analyzer.TagQualityVersion,
			Fresh:         true,
		}); err != nil {
			t.Fatalf("seed cached verdict: %v", err)
		}

		kept, decisions, err := a.ApplyTagQuality(ctx, kbInput(novelAnalysis("cached emission container"), docID), "")
		if err != nil {
			t.Fatalf("ApplyTagQuality() error = %v", err)
		}
		adjAssertEqual(t, len(kept), 1, "the ordinary emission survives the gray band")
		adjAssertEqual(t, decisions["cached emission container"].Outcome, tags.AdmissionDefer, "decision outcome")
		adjAssertEqual(t, adj.qualityCall, 0, "the cache answers without a judge call")
	})
}

func TestApplyTagQuality_BatchesJudgeCalls(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	var batchSizes []int
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		batchSizes = append(batchSizes, len(candidates))
		results := make([]analyzer.TagQualityResult, len(candidates))
		for i, c := range candidates {
			if c.Index != i {
				t.Errorf("candidate index = %d at position %d, want a batch-local index", c.Index, i)
			}
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				Dimension:     true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        true,
				NotFormGenre:  true,
			}
		}
		return results, nil
	}
	adj.partFn = partsDimensional
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "quality-batch-doc")

	// one candidate past the batch size: a single unbounded judge call
	// would show up as one oversized batch
	const n = qualityBatchSize + 1
	analysis := &tools.ContentAnalysisResult{}
	for i := range n {
		name := fmt.Sprintf("batched candidate %d", i)
		analysis.Tags = append(analysis.Tags, name)
		analysis.TagDetails = append(analysis.TagDetails, analyzer.TagDetail{Term: name, Category: analyzer.TagCategoryTopic})
	}

	kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}, "")
	if err != nil {
		t.Fatalf("ApplyTagQuality() error = %v", err)
	}
	if !reflect.DeepEqual(batchSizes, []int{qualityBatchSize, 1}) {
		t.Errorf("batch sizes = %v, want [%d 1]", batchSizes, qualityBatchSize)
	}
	adjAssertEqual(t, adj.qualityCall, 2, "the candidate list is split across bounded calls")
	adjAssertEqual(t, len(decisions), n, "every candidate carries a decision")
	adjAssertEqual(t, len(kept), n, "no candidate is dropped by the batching")
}

// TestApplyTagQuality_PersonGateway pins the person branch end to end through the gate: a documented
// individual drops the tag with a person_facet rejection row, while a non-real class keeps it under a
// person_review defer whose stored criteria re-derive to the same outcome.
func TestApplyTagQuality_PersonGateway(t *testing.T) {
	cases := []struct {
		name        string
		personClass string
		wantKept    bool
		wantOutcome string
		wantReason  string
	}{
		{"a documented individual rejects", types.PersonClassRealIndividual, false, "reject", tags.ReasonPersonFacet},
		{"a mythological class holds for review", types.PersonClassMythologicalOrLegendary, true, "defer", tags.ReasonPersonReview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, q, adj := newTestAdjudicator(t)
			setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
			setUnexportedField(t, a.runner, "tagQualityJudge", adj)

			adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
				results := make([]analyzer.TagQualityResult, len(candidates))
				for i, c := range candidates {
					results[i] = analyzer.TagQualityResult{
						Index:         c.Index,
						SubjectMatter: true,
						Dimension:     true,
						PersonClass:   tc.personClass,
						Atomic:        true,
						NotFormGenre:  true,
					}
				}
				return results, nil
			}
			adj.partFn = partsDimensional
			ctx := context.Background()
			docID, _ := database.CreateTestDocument(t, q, "person-gateway-doc")

			const name = "marie curie"
			analysis := &tools.ContentAnalysisResult{
				Tags:       []string{name},
				TagDetails: []analyzer.TagDetail{{Term: name, Category: analyzer.TagCategoryTopic}},
			}
			kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}, "")
			if err != nil {
				t.Fatalf("ApplyTagQuality() error = %v", err)
			}

			if tc.wantKept {
				adjAssertEqual(t, len(kept), 1, "kept contains the deferred tag")
				adjAssertEqual(t, kept[0], name, "kept tag name")
				decision, ok := decisions[name]
				if !ok {
					t.Fatalf("decisions missing %q", name)
				}
				adjAssertEqual(t, decision.Outcome.String(), "defer", "decision outcome")
				adjAssertEqual(t, decision.Reason, tc.wantReason, "decision reason")
			} else {
				adjAssertEqual(t, len(kept), 0, "a person_facet reject drops the tag")
				if _, ok := decisions[name]; ok {
					t.Errorf("a rejected tag carries no decision: %v", decisions[name])
				}
			}

			rows, err := q.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
				PolicyVersion: analyzer.TagQualityVersion,
				TagNames:      []string{name},
			})
			if err != nil {
				t.Fatalf("read quality row: %v", err)
			}
			if len(rows) != 1 {
				t.Fatalf("quality rows for %q = %d, want 1", name, len(rows))
			}
			adjAssertEqual(t, rows[0].Outcome.String, tc.wantOutcome, "quality outcome")
			adjAssertEqual(t, rows[0].Pass, false, "quality pass")
		})
	}
}

func partsDimensional(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	results := make([]analyzer.TagPartResult, len(values))
	for i := range values {
		results[i] = analyzer.TagPartResult{Index: i, Dimensional: true}
	}
	return results, nil
}

func partsContainer(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	results := make([]analyzer.TagPartResult, len(values))
	for i := range values {
		results[i] = analyzer.TagPartResult{Index: i}
	}
	return results, nil
}

func partsDeferred(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	results := make([]analyzer.TagPartResult, len(values))
	for i := range values {
		results[i] = analyzer.TagPartResult{Index: i, Dimensional: true, Defer: true}
	}
	return results, nil
}

func compoundsStatus(status analyzer.TagCompoundStatus) func(context.Context, []string) ([]analyzer.TagCompoundResult, error) {
	return func(_ context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
		results := make([]analyzer.TagCompoundResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagCompoundResult{Index: i, Status: status}
		}
		return results, nil
	}
}

func compoundsDeferred(_ context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
	results := make([]analyzer.TagCompoundResult, len(candidates))
	for i := range candidates {
		results[i] = analyzer.TagCompoundResult{Index: i, Status: analyzer.TagCompoundComposition, Defer: true}
	}
	return results, nil
}

func newSplitAdjudicator(t *testing.T, adj *mockAdjudicator, buf *bytes.Buffer) (*Adjudicator, int64) {
	t.Helper()
	logger := log.NewDiscardLogger()
	if buf != nil {
		logger = log.NewLoggerWithWriter(buf)
	}
	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0, MaxRetries: 1},
			TagLexicalGate: config.TagLexicalGateConfig{Timeout: 0, MaxRetries: 1},
			ContentAnalyzer: config.ContentAnalyzerConfig{
				Llm: config.LlmConfig{Model: "test-model"},
			},
		},
	}
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", logger)
	setUnexportedField(t, runner, "config", cfg)
	if adj != nil {
		setUnexportedField(t, runner, "tagAdjudicator", adj)
		setUnexportedField(t, runner, "tagLexicalGate", adj)
		setUnexportedField(t, runner, "tagAdjudicatorModel", "test-model")
		setUnexportedField(t, runner, "tagLexicalGateModel", "test-model")
	}
	q, db := database.NewTestQueries(t)
	t.Cleanup(func() { db.Close() })
	for _, table := range []string{"tag_part_dimension_event", "tag_compound_status_event", "tag_composition_event", "tag_phrase_fold_event", "tag_operator_split"} {
		if _, err := db.ExecContext(context.Background(), "DELETE FROM "+table); err != nil {
			t.Fatalf("reset %s: %v", table, err)
		}
	}
	docID := database.CreateUniqueDocument(t, q, "decompose-split")
	return &Adjudicator{queries: q, logger: logger, runner: runner}, docID
}

// seedOperatorRule records one operator split rule under the store's name recipe and removes it again
// when the test ends, so a rule cannot leak into another test sharing the package database.
func seedOperatorRule(t *testing.T, a *Adjudicator, name string, parts []string) {
	t.Helper()
	candidate := tags.StoredName(name)
	if err := a.queries.UpsertTagOperatorSplit(context.Background(), database.UpsertTagOperatorSplitParams{
		Candidate: candidate,
		Parts:     parts,
	}); err != nil {
		t.Fatalf("seed operator rule: %v", err)
	}
	t.Cleanup(func() {
		if _, err := a.queries.DeleteTagOperatorSplit(context.Background(), candidate); err != nil {
			t.Errorf("cleanup operator rule: %v", err)
		}
	})
}

func TestDecomposeTags_WithoutAdjudicator(t *testing.T) {
	a, _ := newSplitAdjudicator(t, nil, nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)

	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"conjunction joint splits deterministically", []string{"supply and demand"}, []string{"supply", "demand"}},
		{"non-conjunction compound passes whole", []string{"russian history"}, []string{"russian history"}},
		{"lexical unit passes whole", []string{"machine learning"}, []string{"machine learning"}},
		{"single word is never a candidate", []string{"physics"}, []string{"physics"}},
		{"four-word name is not a compound", []string{"one two three four"}, []string{"one two three four"}},
		{"non-latin name passes whole", []string{"история россии"}, []string{"история россии"}},
		{"split dedupes with an existing tag", []string{"supply and demand", "supply"}, []string{"supply", "demand"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, _, _ := a.DecomposeTags(context.Background(), tt.in, nil, nil, filter, 0, "")
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DecomposeTags(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestDecomposeTags_TwoPassDecision(t *testing.T) {
	tests := []struct {
		name       string
		names      []string
		title      string
		partFn     func(context.Context, []string) ([]analyzer.TagPartResult, error)
		compoundFn func(context.Context, []string) ([]analyzer.TagCompoundResult, error)
		want       []string
	}{
		{
			name:       "composition with dimensional parts splits",
			names:      []string{"machine learning"},
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			want:       []string{"machine", "learning"},
		},
		{
			name:       "named unit with non-dimensional parts keeps",
			names:      []string{"machine learning"},
			partFn:     partsContainer,
			compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
			want:       []string{"machine learning"},
		},
		{
			name:       "composition against a non-dimensional part keeps",
			names:      []string{"machine learning"},
			partFn:     partsContainer,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			want:       []string{"machine learning"},
		},
		{
			name:       "no dimension with non-dimensional parts drops",
			names:      []string{"machine learning"},
			partFn:     partsContainer,
			compoundFn: compoundsStatus(analyzer.TagCompoundNoDimension),
			want:       []string{},
		},
		{
			name:       "no dimension against dimensional parts keeps with its parts alongside",
			names:      []string{"machine learning"},
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundNoDimension),
			want:       []string{"machine learning", "machine", "learning"},
		},
		{
			name:       "deferred compound keeps with its parts alongside",
			names:      []string{"machine learning"},
			partFn:     partsDimensional,
			compoundFn: compoundsDeferred,
			want:       []string{"machine learning", "machine", "learning"},
		},
		{
			name:       "deferred part keeps",
			names:      []string{"machine learning"},
			partFn:     partsDeferred,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			want:       []string{"machine learning"},
		},
		{
			name:  "judge failure keeps",
			names: []string{"machine learning"},
			partFn: func(context.Context, []string) ([]analyzer.TagPartResult, error) {
				return nil, context.DeadlineExceeded
			},
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			want:       []string{"machine learning"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adj := &mockAdjudicator{partFn: tt.partFn, compoundFn: tt.compoundFn}
			a, docID := newSplitAdjudicator(t, adj, nil)
			filter := analyzer.NewTagFilter(nil, nil, nil)
			got, _, _, _ := a.DecomposeTags(context.Background(), tt.names, nil, nil, filter, docID, "")
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DecomposeTags(%v) = %v, want %v", tt.names, got, tt.want)
			}
		})
	}
}

func TestDecomposeTags_CachedVerdictSkipsJudge(t *testing.T) {
	adj := &mockAdjudicator{
		partFn:     partsDimensional,
		compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
	}
	a, docID := newSplitAdjudicator(t, adj, nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)

	a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
	_, cached, _, _ := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")

	adjAssertEqual(t, adj.partCall, 1, "part judge calls after the persisted cache hit")
	adjAssertEqual(t, adj.compoundCall, 1, "compound judge calls after the persisted cache hit")
	adjAssertEqual(t, len(cached), 1, "composition rows on the cache hit")
	adjAssertEqual(t, cached[0].Disposition, tags.CompositionSplit, "cached verdict keeps its split")
	adjAssertEqual(t, cached[0].Reason, tags.CompositionReasonCached, "cached verdict's reason")
	adjAssertEqual(t, cached[0].Model, "test-model", "a cache-applied verdict carries the judging model")
}

func TestDecomposeTags_SplitLogCarriesVersion(t *testing.T) {
	var buf bytes.Buffer
	adj := &mockAdjudicator{
		partFn:     partsDimensional,
		compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
	}
	a, docID := newSplitAdjudicator(t, adj, &buf)
	filter := analyzer.NewTagFilter(nil, nil, nil)

	a.DecomposeTags(context.Background(), []string{"russian history"}, nil, nil, filter, docID, "")

	want := "tag split[" + analyzer.TagSplitVersion + "]"
	if !strings.Contains(buf.String(), want) {
		t.Errorf("split log = %q, want it to carry %q", buf.String(), want)
	}
}

func TestDecomposeTags_NoVerdictWarns(t *testing.T) {
	var buf bytes.Buffer
	adj := &mockAdjudicator{
		partFn:     partsDimensional,
		compoundFn: compoundsStatus(""),
	}
	a, docID := newSplitAdjudicator(t, adj, &buf)
	filter := analyzer.NewTagFilter(nil, nil, nil)
	ctx := context.Background()

	got, rows, alongside, _ := a.DecomposeTags(ctx, []string{"machine learning"}, nil, nil, filter, docID, "")

	adjAssertEqual(t, len(got), 3, "the undecided keep stands whole and applies its dimensional parts alongside")
	adjAssertEqual(t, rows[0].Reason, tags.CompositionReasonJudgeUnavailable, "keep reason")
	wantAlongside := map[string][]string{"machine learning": {"machine", "learning"}}
	if !reflect.DeepEqual(alongside, wantAlongside) {
		t.Errorf("alongside = %#v, want the judged keep's applied parts %#v", alongside, wantAlongside)
	}
	out := buf.String()
	if !strings.Contains(out, "<4>WARN") {
		t.Errorf("expected a WARN level line, got:\n%s", out)
	}
	if !strings.Contains(out, `compound judge returned no status for "machine learning"`) {
		t.Errorf("expected the WARN to name the judge and candidate, got:\n%s", out)
	}
}

func TestDecomposeTags_StoreKeyedCompoundSkipsJudgment(t *testing.T) {
	var buf bytes.Buffer
	adj := &mockAdjudicator{
		partFn:     partsDimensional,
		compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
	}
	a, docID := newSplitAdjudicator(t, adj, &buf)
	filter := analyzer.NewTagFilter(nil, nil, nil)
	storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}

	if err := a.queries.InsertTagCompositionEvent(context.Background(), database.InsertTagCompositionEventParams{
		DocumentID:      sql.NullInt64{Int64: docID, Valid: true},
		Candidate:       tags.StoredName("machine learning"),
		Parts:           json.RawMessage("[]"),
		Disposition:     string(tags.CompositionKeep),
		Reason:          tags.CompositionReasonNamedUnit,
		CriteriaVersion: analyzer.TagSplitVersion,
	}); err != nil {
		t.Fatalf("seed composition row: %v", err)
	}

	got, rows, _, _ := a.DecomposeTags(context.Background(), []string{"machine learning"}, storeKeys, nil, filter, docID, "")

	adjAssertEqual(t, adj.partCall, 0, "a store-keyed compound never reaches the part judge")
	adjAssertEqual(t, adj.compoundCall, 0, "a store-keyed compound never reaches the compound judge")
	if !reflect.DeepEqual(got, []string{"machine learning"}) {
		t.Errorf("DecomposeTags = %v, want the compound whole", got)
	}
	adjAssertEqual(t, len(rows), 0, "the skip writes no composition row")
	if !strings.Contains(buf.String(), `skip "machine learning" (reason=store_existing disposition=keep)`) {
		t.Errorf("skip must log its reason, got:\n%s", buf.String())
	}
}

// TestDecomposeTags_OperatorRuleSubstitutesBeforeJudgment pins the operator split rule as an application:
// the recorded parts replace the name before classification — no judge calls, no composition row — whether
// or not the name is store-present or compound-shaped, and with or without an adjudicator configured.
func TestDecomposeTags_OperatorRuleSubstitutesBeforeJudgment(t *testing.T) {
	t.Run("a ruled compound is replaced by its parts without judgment", func(t *testing.T) {
		adj := &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		seedOperatorRule(t, a, "machine learning", []string{"machine", "learning"})
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"machine", "learning"}) {
			t.Errorf("DecomposeTags = %v, want the recorded parts", got)
		}
		adjAssertEqual(t, adj.partCall, 0, "part judge calls for a ruled name")
		adjAssertEqual(t, adj.compoundCall, 0, "compound judge calls for a ruled name")
		adjAssertEqual(t, len(rows), 0, "composition rows for an applied rule")
	})

	t.Run("a ruled single word is substituted too", func(t *testing.T) {
		adj := &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		seedOperatorRule(t, a, "photosynthesis", []string{"photo", "synthesis"})
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, err := a.DecomposeTags(context.Background(), []string{"photosynthesis"}, nil, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"photo", "synthesis"}) {
			t.Errorf("DecomposeTags = %v, want the recorded parts", got)
		}
		adjAssertEqual(t, adj.partCall, 0, "part judge calls for a ruled single word")
		adjAssertEqual(t, len(rows), 0, "composition rows for an applied rule")
	})

	t.Run("a rule outranks the store-existing skip", func(t *testing.T) {
		adj := &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		seedOperatorRule(t, a, "machine learning", []string{"machine", "learning"})
		filter := analyzer.NewTagFilter(nil, nil, nil)
		storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}

		got, rows, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, storeKeys, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"machine", "learning"}) {
			t.Errorf("DecomposeTags = %v, want the recorded parts instead of the store value", got)
		}
		adjAssertEqual(t, adj.partCall, 0, "part judge calls when the rule outranks the store")
		adjAssertEqual(t, adj.compoundCall, 0, "compound judge calls when the rule outranks the store")
		adjAssertEqual(t, len(rows), 0, "composition rows when the rule outranks the store")
	})

	t.Run("a rule applies with the adjudicator disabled", func(t *testing.T) {
		a, docID := newSplitAdjudicator(t, nil, nil)
		seedOperatorRule(t, a, "machine learning", []string{"machine", "learning"})
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"machine", "learning"}) {
			t.Errorf("DecomposeTags = %v, want the recorded parts", got)
		}
		adjAssertEqual(t, len(rows), 0, "composition rows for an applied rule")
	})
}

// TestDecomposeTags_ChainedRuleExpandsToFixpoint pins the fixpoint application of recorded rules: a rule
// whose parts name another rule's candidate resolves through the whole chain in one emission, so the
// intermediate compound the first rule's parts produce is never born whole.
func TestDecomposeTags_ChainedRuleExpandsToFixpoint(t *testing.T) {
	a, docID := newSplitAdjudicator(t, nil, nil)
	seedOperatorRule(t, a, "it certification", []string{"certification", "it"})
	seedOperatorRule(t, a, "it", []string{"information", "technology"})
	filter := analyzer.NewTagFilter(nil, nil, nil)

	got, _, _, err := a.DecomposeTags(context.Background(), []string{"it certification"}, nil, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"certification", "information", "technology"}) {
		t.Errorf("DecomposeTags = %v, want the full chain resolution", got)
	}
}

// TestDecomposeTags_RuleCycleTerminates pins the bounded substitution: two rules naming each other's
// candidate cannot loop the fixpoint, so the emission degrades to the name the cycle last reached instead
// of hanging or re-expanding forever.
func TestDecomposeTags_RuleCycleTerminates(t *testing.T) {
	a, docID := newSplitAdjudicator(t, nil, nil)
	seedOperatorRule(t, a, "alpha", []string{"beta"})
	seedOperatorRule(t, a, "beta", []string{"alpha"})
	filter := analyzer.NewTagFilter(nil, nil, nil)

	got, _, _, err := a.DecomposeTags(context.Background(), []string{"alpha"}, nil, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Errorf("DecomposeTags = %v, want the cycle degraded to its residue", got)
	}
}

// TestDecomposeTags_RuledSplitComponentExpands pins the derived-name substitution: a judged split's
// components are re-checked against the recorded rules, so a ruled component is replaced in the emitted
// list and the composition row's parts record the applied names the store will resolve to.
func TestDecomposeTags_RuledSplitComponentExpands(t *testing.T) {
	adj := &mockAdjudicator{
		partFn:     partsDimensional,
		compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
	}
	a, docID := newSplitAdjudicator(t, adj, nil)
	seedOperatorRule(t, a, "machine", []string{"device"})
	filter := analyzer.NewTagFilter(nil, nil, nil)

	got, rows, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"device", "learning"}) {
		t.Errorf("DecomposeTags = %v, want the ruled component substituted", got)
	}
	adjAssertEqual(t, adj.partCall, 1, "part judge calls for the judged split")
	adjAssertEqual(t, adj.compoundCall, 1, "compound judge calls for the judged split")
	adjAssertEqual(t, len(rows), 1, "the judged split writes its row")
	if !reflect.DeepEqual(rows[0].Parts, []string{"device", "learning"}) {
		t.Errorf("split row parts = %v, want the applied names", rows[0].Parts)
	}
}

// TestDecomposeTags_AlongsidePartCarryingRuleExpands pins the derived-part substitution on the
// parts-alongside path: a kept store-existing compound's cached coverage parts are re-checked against the
// recorded rules, so a ruled part is replaced by its applied names instead of being born whole.
func TestDecomposeTags_AlongsidePartCarryingRuleExpands(t *testing.T) {
	adj := &mockAdjudicator{partFn: partsDimensional, compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
	a, docID := newSplitAdjudicator(t, adj, nil)
	seedOperatorRule(t, a, "machine", []string{"device"})
	filter := analyzer.NewTagFilter(nil, nil, nil)
	storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}
	ctx := context.Background()

	if err := a.queries.InsertTagCompositionEvent(ctx, database.InsertTagCompositionEventParams{
		DocumentID:      sql.NullInt64{Int64: docID, Valid: true},
		Candidate:       tags.StoredName("machine learning"),
		Parts:           json.RawMessage("[]"),
		Disposition:     string(tags.CompositionKeep),
		Reason:          tags.CompositionReasonNamedUnit,
		CriteriaVersion: analyzer.TagSplitVersion,
	}); err != nil {
		t.Fatalf("seed composition row: %v", err)
	}
	for _, value := range []string{"machine", "learning"} {
		if _, err := a.queries.InsertTagPartDimensionEvent(ctx, database.InsertTagPartDimensionEventParams{
			DocumentID:    sql.NullInt64{Int64: docID, Valid: true},
			Value:         value,
			Criteria:      json.RawMessage("{}"),
			Dimensional:   true,
			PolicyVersion: analyzer.TagPartDimensionVersion,
		}); err != nil {
			t.Fatalf("seed part verdict for %q: %v", value, err)
		}
	}

	want := []string{"machine learning", "device", "learning"}
	got, rows, alongside, err := a.DecomposeTags(ctx, []string{"machine learning"}, storeKeys, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DecomposeTags = %v, want the keep with its ruled coverage part substituted %v", got, want)
	}
	if wantAlongside := map[string][]string{"machine learning": {"device", "learning"}}; !reflect.DeepEqual(alongside, wantAlongside) {
		t.Errorf("alongside = %v, want the expanded applied parts %v", alongside, wantAlongside)
	}
	adjAssertEqual(t, adj.partCall, 0, "coverage reads the part cache, never the judge")
	adjAssertEqual(t, adj.compoundCall, 0, "a decided compound is never re-judged")
	adjAssertEqual(t, len(rows), 0, "an application writes no composition row")
}

// TestDecomposeTags_StoreExistingReJudgedUntilDecided pins the evidence-aware skip: a store-present
// compound is an application only once a current-version verdict exists, so one with no composition row
// and one carrying only a degraded judge_unavailable keep both re-enter judgment on the next emission.
func TestDecomposeTags_StoreExistingReJudgedUntilDecided(t *testing.T) {
	tests := []struct {
		name string
		seed func(t *testing.T, a *Adjudicator, docID int64)
	}{
		{
			name: "no verdict row under the current criteria version",
			seed: func(t *testing.T, a *Adjudicator, docID int64) {},
		},
		{
			name: "a degraded keep is not a decision",
			seed: func(t *testing.T, a *Adjudicator, docID int64) {
				t.Helper()
				if err := a.queries.InsertTagCompositionEvent(context.Background(), database.InsertTagCompositionEventParams{
					DocumentID:      sql.NullInt64{Int64: docID, Valid: true},
					Candidate:       tags.StoredName("machine learning"),
					Parts:           json.RawMessage("[]"),
					Disposition:     string(tags.CompositionKeep),
					Reason:          tags.CompositionReasonJudgeUnavailable,
					CriteriaVersion: analyzer.TagSplitVersion,
				}); err != nil {
					t.Fatalf("seed degraded composition row: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			adj := &mockAdjudicator{partFn: partsDimensional, compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
			a, docID := newSplitAdjudicator(t, adj, &buf)
			filter := analyzer.NewTagFilter(nil, nil, nil)
			storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}
			tt.seed(t, a, docID)

			got, rows, _, _ := a.DecomposeTags(context.Background(), []string{"machine learning"}, storeKeys, nil, filter, docID, "")

			adjAssertEqual(t, adj.partCall, 1, "the undecided compound reaches the part judge once")
			adjAssertEqual(t, adj.compoundCall, 1, "the undecided compound reaches the compound judge once")
			if !reflect.DeepEqual(got, []string{"machine", "learning"}) {
				t.Errorf("DecomposeTags = %v, want the compound split into its judged parts", got)
			}
			adjAssertEqual(t, len(rows), 1, "the verdict the next emission can skip on is written")
			if !strings.Contains(buf.String(), "re-judged (reason=undecided)") {
				t.Errorf("re-judgment must be observable in the log, got:\n%s", buf.String())
			}
		})
	}
}

// TestDecomposeTags_StoreExistingKeepAppliesCachedParts pins the parts-alongside coverage of a compound
// the store already holds: the decided keep is skipped before judgment, yet its judged-dimensional parts
// are applied from the persisted cache on every emission — no model call, no composition row, idempotent.
func TestDecomposeTags_StoreExistingKeepAppliesCachedParts(t *testing.T) {
	var buf bytes.Buffer
	adj := &mockAdjudicator{partFn: partsDimensional, compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
	a, docID := newSplitAdjudicator(t, adj, &buf)
	filter := analyzer.NewTagFilter(nil, nil, nil)
	storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}
	ctx := context.Background()

	if err := a.queries.InsertTagCompositionEvent(ctx, database.InsertTagCompositionEventParams{
		DocumentID:      sql.NullInt64{Int64: docID, Valid: true},
		Candidate:       tags.StoredName("machine learning"),
		Parts:           json.RawMessage("[]"),
		Disposition:     string(tags.CompositionKeep),
		Reason:          tags.CompositionReasonNamedUnit,
		CriteriaVersion: analyzer.TagSplitVersion,
	}); err != nil {
		t.Fatalf("seed composition row: %v", err)
	}
	for _, value := range []string{"machine", "learning"} {
		if _, err := a.queries.InsertTagPartDimensionEvent(ctx, database.InsertTagPartDimensionEventParams{
			DocumentID:    sql.NullInt64{Int64: docID, Valid: true},
			Value:         value,
			Criteria:      json.RawMessage("{}"),
			Dimensional:   true,
			PolicyVersion: analyzer.TagPartDimensionVersion,
		}); err != nil {
			t.Fatalf("seed part verdict for %q: %v", value, err)
		}
	}

	want := []string{"machine learning", "machine", "learning"}
	got, rows, alongside, _ := a.DecomposeTags(ctx, []string{"machine learning"}, storeKeys, nil, filter, docID, "")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DecomposeTags = %v, want the keep with its cached parts alongside %v", got, want)
	}
	if wantAlongside := map[string][]string{"machine learning": {"machine", "learning"}}; !reflect.DeepEqual(alongside, wantAlongside) {
		t.Errorf("alongside = %v, want the store-existing keep's coverage parts %v", alongside, wantAlongside)
	}
	adjAssertEqual(t, adj.partCall, 0, "coverage reads the part cache, never the judge")
	adjAssertEqual(t, adj.compoundCall, 0, "a decided compound is never re-judged")
	adjAssertEqual(t, len(rows), 0, "an application writes no composition row")
	if !strings.Contains(buf.String(), `applies parts ["machine" "learning"] alongside`) {
		t.Errorf("coverage must be observable in the log, got:\n%s", buf.String())
	}

	again, rowsAgain, _, _ := a.DecomposeTags(ctx, []string{"machine learning"}, storeKeys, nil, filter, docID, "")
	if !reflect.DeepEqual(again, want) {
		t.Errorf("second emission = %v, want the same idempotent coverage %v", again, want)
	}
	adjAssertEqual(t, adj.partCall, 0, "re-emission still makes no model call")
	adjAssertEqual(t, len(rowsAgain), 0, "re-emission still writes no row")
}

// TestDecomposeTags_StoreExistingWithoutAdjudicatorStaysSkipped pins the bounded journal: without a
// judge no verdict is reachable, so a store-present compound is skipped instead of re-judged — re-judging
// would append a judge_unavailable keep on every emission and never converge.
func TestDecomposeTags_StoreExistingWithoutAdjudicatorStaysSkipped(t *testing.T) {
	var buf bytes.Buffer
	adj := &mockAdjudicator{partFn: partsDimensional, compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
	a, docID := newSplitAdjudicator(t, adj, &buf)
	setUnexportedField(t, a.runner, "tagAdjudicator", nil)
	setUnexportedField(t, a.runner, "tagLexicalGate", nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)
	storeKeys := map[string]struct{}{tags.Key("machine learning"): {}}

	got, rows, _, _ := a.DecomposeTags(context.Background(), []string{"machine learning"}, storeKeys, nil, filter, docID, "")

	if !reflect.DeepEqual(got, []string{"machine learning"}) {
		t.Errorf("DecomposeTags = %v, want the compound whole", got)
	}
	adjAssertEqual(t, len(rows), 0, "the skip writes no composition row, so the journal cannot grow")
	if !strings.Contains(buf.String(), "undecided, no adjudicator") {
		t.Errorf("the no-adjudicator skip must be observable in the log, got:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "re-judged") {
		t.Errorf("without a judge nothing may be re-judged, got:\n%s", buf.String())
	}
}

func TestDecomposeTags_CompositionRows(t *testing.T) {
	tests := []struct {
		name     string
		adj      *mockAdjudicator // nil runs without an adjudicator
		names    []string
		docTypes []string
		promoted []string // names counted as promoted store labels by the reconstructibility signal
		want     tags.CompositionRow
	}{
		{
			name: "fresh composition split carries parts, judge, and model",
			adj: &mockAdjudicator{
				partFn:     partsDimensional,
				compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			},
			names: []string{"machine learning"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Parts:           []string{"machine", "learning"},
				Disposition:     tags.CompositionSplit,
				Reason:          tags.CompositionReasonJudge,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "test-model",
				Reconstructible: new(false),
			},
		},
		{
			name: "named unit keeps with the decision reason",
			adj: &mockAdjudicator{
				partFn:     partsContainer,
				compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
			},
			names: []string{"machine learning"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonNamedUnit,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "test-model",
				Reconstructible: new(false),
			},
		},
		{
			name: "components failing validation keep with their own reason",
			adj: &mockAdjudicator{
				partFn:     partsDimensional,
				compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			},
			names:    []string{"machine learning"},
			docTypes: []string{"machine"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonInvalidComponents,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "test-model",
				Reconstructible: new(false),
			},
		},
		{
			name: "a failed judge keeps with judge_unavailable and no model",
			adj: &mockAdjudicator{
				partFn: partsDimensional,
				compoundFn: func(context.Context, []string) ([]analyzer.TagCompoundResult, error) {
					return nil, context.DeadlineExceeded
				},
			},
			names: []string{"machine learning"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Parts:           []string{"machine", "learning"},
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonJudgeUnavailable,
				CriteriaVersion: analyzer.TagSplitVersion,
				Reconstructible: new(false),
			},
		},
		{
			name:  "the conjunction grammar fallback splits with its own reason",
			adj:   nil,
			names: []string{"supply and demand"},
			want: tags.CompositionRow{
				Candidate:       "supply and demand",
				Parts:           []string{"supply", "demand"},
				Disposition:     tags.CompositionSplit,
				Reason:          tags.CompositionReasonConjunction,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "deterministic",
			},
		},
		{
			name:  "without a judge a non-joint compound keeps as unavailable",
			adj:   nil,
			names: []string{"russian history"},
			want: tags.CompositionRow{
				Candidate:       "russian history",
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonJudgeUnavailable,
				CriteriaVersion: analyzer.TagSplitVersion,
			},
		},
		{
			name: "a named unit whose parts are established holds reconstructible",
			adj: &mockAdjudicator{
				partFn:     partsDimensional,
				compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
			},
			names:    []string{"machine learning"},
			promoted: []string{"machine", "learning"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Parts:           []string{"machine", "learning"},
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonNamedUnitReconstructible,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "test-model",
				Reconstructible: new(true),
			},
		},
		{
			name: "the same named unit without an established store view is a relational keep",
			adj: &mockAdjudicator{
				partFn:     partsDimensional,
				compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
			},
			names: []string{"machine learning"},
			want: tags.CompositionRow{
				Candidate:       "machine learning",
				Parts:           []string{"machine", "learning"},
				Disposition:     tags.CompositionKeep,
				Reason:          tags.CompositionReasonRelationalKeep,
				CriteriaVersion: analyzer.TagSplitVersion,
				Model:           "test-model",
				Reconstructible: new(false),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, docID := newSplitAdjudicator(t, tt.adj, nil)
			filter := analyzer.NewTagFilter(nil, nil, tt.docTypes)

			_, rows, _, _ := a.DecomposeTags(context.Background(), tt.names, nil, tags.StoreNames(tt.promoted), filter, docID, "")

			if len(rows) != 1 {
				t.Fatalf("composition rows = %d, want 1", len(rows))
			}
			assertCompositionRow(t, rows[0], tt.want)
		})
	}
}

func assertCompositionRow(t *testing.T, got, want tags.CompositionRow) {
	t.Helper()
	if got.Candidate != want.Candidate {
		t.Errorf("Candidate = %q, want %q", got.Candidate, want.Candidate)
	}
	if got.Disposition != want.Disposition {
		t.Errorf("Disposition = %s, want %s", got.Disposition, want.Disposition)
	}
	if got.Reason != want.Reason {
		t.Errorf("Reason = %s, want %s", got.Reason, want.Reason)
	}
	if !reflect.DeepEqual(got.Parts, want.Parts) {
		t.Errorf("Parts = %v, want %v", got.Parts, want.Parts)
	}
	if got.CriteriaVersion != want.CriteriaVersion {
		t.Errorf("CriteriaVersion = %s, want %s", got.CriteriaVersion, want.CriteriaVersion)
	}
	if got.Model != want.Model {
		t.Errorf("Model = %s, want %s", got.Model, want.Model)
	}
	switch {
	case (got.Reconstructible == nil) != (want.Reconstructible == nil):
		t.Errorf("Reconstructible = %v, want %v", got.Reconstructible, want.Reconstructible)
	case got.Reconstructible != nil && *got.Reconstructible != *want.Reconstructible:
		t.Errorf("Reconstructible = %v, want %v", *got.Reconstructible, *want.Reconstructible)
	}
}

func TestDecomposeTags_FoldResolvesPartsBeforeFilter(t *testing.T) {
	ctx := context.Background()
	storeView := tags.StoreNames([]string{"mexico", "revolution"})
	splitCompounds := func() *mockAdjudicator {
		return &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}
	}

	t.Run("parts land on their store anchors", func(t *testing.T) {
		a, docID := newSplitAdjudicator(t, splitCompounds(), nil)
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, _ := a.DecomposeTags(ctx, []string{"mexican revolution"}, nil, storeView, filter, docID, "")

		want := []string{"mexico", "revolution"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("DecomposeTags = %v, want the fold-resolved parts %v", got, want)
		}
		if len(rows) != 1 {
			t.Fatalf("composition rows = %d, want 1", len(rows))
		}
		if rows[0].Disposition != tags.CompositionSplit {
			t.Errorf("Disposition = %s, want split", rows[0].Disposition)
		}
		if !reflect.DeepEqual(rows[0].Parts, want) {
			t.Errorf("row Parts = %v, want the resolved parts %v", rows[0].Parts, want)
		}
	})

	t.Run("the parts pass judges the resolved value", func(t *testing.T) {
		var judged []string
		adj := &mockAdjudicator{
			partFn: func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
				judged = append(judged, values...)
				return partsDimensional(context.Background(), values)
			},
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, _, _, _ := a.DecomposeTags(ctx, []string{"mexican revolution"}, nil, storeView, filter, docID, "")
		if !reflect.DeepEqual(got, []string{"mexico", "revolution"}) {
			t.Errorf("DecomposeTags = %v, want the fold-resolved parts", got)
		}
		// the fan adds the literal bigram: it is judged too, so a bigram value such as `civil war` can carry
		// its own dimensional verdict
		for _, v := range judged {
			if v != "mexico" && v != "revolution" && v != "mexican revolution" {
				t.Errorf("parts pass judged %q, want the fan members only", v)
			}
		}
		if len(judged) != 3 {
			t.Errorf("parts pass judged %v, want the two resolved singles and the literal bigram", judged)
		}
	})

	t.Run("without a store view the parts pass through", func(t *testing.T) {
		a, docID := newSplitAdjudicator(t, splitCompounds(), nil)
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, _ := a.DecomposeTags(ctx, []string{"mexican revolution"}, nil, nil, filter, docID, "")

		want := []string{"mexican", "revolution"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("DecomposeTags = %v, want the unresolved parts %v", got, want)
		}
		if len(rows) != 1 || rows[0].Disposition != tags.CompositionSplit {
			t.Errorf("rows = %+v, want one split row", rows)
		}
	})

	t.Run("the hard rules evaluate the resolved part", func(t *testing.T) {
		// "mexico" is a document-type token: the rule must see the part
		// after the fold, so only one survivor remains and the compound
		// stays whole
		a, docID := newSplitAdjudicator(t, splitCompounds(), nil)
		filter := analyzer.NewTagFilter(nil, nil, []string{"mexico"})

		got, rows, _, _ := a.DecomposeTags(ctx, []string{"mexican revolution"}, nil, storeView, filter, docID, "")

		if !reflect.DeepEqual(got, []string{"mexican revolution"}) {
			t.Errorf("DecomposeTags = %v, want the compound kept whole", got)
		}
		if len(rows) != 1 {
			t.Fatalf("composition rows = %d, want 1", len(rows))
		}
		if rows[0].Disposition != tags.CompositionKeep {
			t.Errorf("Disposition = %s, want keep", rows[0].Disposition)
		}
		if rows[0].Reason != tags.CompositionReasonInvalidComponents {
			t.Errorf("Reason = %s, want invalid_components", rows[0].Reason)
		}
	})
}

func creditExhausted() error {
	return &analyzer.InsufficientCreditsError{Provider: "test", HTTPStatus: 402}
}

func TestClassifyLlmErrorForJudgedFailures(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want analyzer.LlmErrorAction
	}{
		{"generic provider failure", errors.New("API error: status 500"), analyzer.LlmRetry},
		{"label-wrapped transport failure", fmt.Errorf("tag adjudication: %w", errors.New("send request: connection reset by peer")), analyzer.LlmRetry},
		{"empty response", errors.New("empty response from LLM"), analyzer.LlmRetry},
		{"parse failure", &analyzer.ReplyParseError{Step: "tag adjudication", Model: "test-model", RawLen: 8, RawPrefix: "not json"}, analyzer.LlmAbort},
		{"label-wrapped incomplete reply", fmt.Errorf("tag quality judge: %w", &analyzer.IncompleteReplyError{Missing: []int{1}}), analyzer.LlmAbort},
		{"output cap hit", fmt.Errorf("tag quality judge: %w", &analyzer.OutputCapError{Model: "test-model", Cap: 640}), analyzer.LlmAbort},
		{"credit exhaustion", creditExhausted(), analyzer.LlmNextEndpoint},
		{"label-wrapped credit exhaustion", fmt.Errorf("tag adjudication: %w", creditExhausted()), analyzer.LlmNextEndpoint},
		{"content too large", &analyzer.ContentTooLargeError{EstimatedTokens: 20, MaxInputTokens: 10}, analyzer.LlmAbort},
		{"token limit", &analyzer.TokenLimitError{MaxTokens: 100, RequestedTokens: 200}, analyzer.LlmAbort},
		{"context canceled", context.Canceled, analyzer.LlmAbort},
		{"context deadline exceeded", context.DeadlineExceeded, analyzer.LlmRetry},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := analyzer.ClassifyLlmError(tt.err); got != tt.want {
				t.Errorf("ClassifyLlmError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestDecomposeTags_CreditErrorEscapes(t *testing.T) {
	adj := &mockAdjudicator{
		partFn: func(context.Context, []string) ([]analyzer.TagPartResult, error) {
			return nil, creditExhausted()
		},
	}
	a, docID := newSplitAdjudicator(t, adj, nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)

	got, rows, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
	if err == nil {
		t.Fatal("credit exhaustion must escape DecomposeTags")
	}
	if _, ok := errors.AsType[*analyzer.InsufficientCreditsError](err); !ok {
		t.Errorf("error type = %T, want *analyzer.InsufficientCreditsError", err)
	}
	if got != nil || rows != nil {
		t.Errorf("DecomposeTags returned (%v, %v) alongside the error", got, rows)
	}
	adjAssertEqual(t, adj.partCall, 1, "credit errors are not retried")
	adjAssertEqual(t, adj.compoundCall, 0, "a credit failure in the parts pass never reaches the compound pass")
}

func TestDecomposeTags_TransientFailureRetriesOnce(t *testing.T) {
	adj := &mockAdjudicator{compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
	adj.partFn = func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
		if adj.partCall == 1 {
			return nil, errors.New("API error: status 500")
		}
		return partsDimensional(context.Background(), values)
	}
	a, docID := newSplitAdjudicator(t, adj, nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)

	got, _, _, err := a.DecomposeTags(context.Background(), []string{"machine learning"}, nil, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags() error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{"machine", "learning"}) {
		t.Errorf("DecomposeTags = %v, want the split after the retry", got)
	}
	adjAssertEqual(t, adj.partCall, 2, "a transient failure is retried once")
}

func TestAdjudicateTags_GenericFailureDoesNotDoubleRetry(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagAdjudicator", adj)
	setUnexportedField(t, a.runner, "config", &config.Config{
		Enricher: config.EnricherConfig{
			TagMatcher:     config.TagMatcherConfig{Timeout: 0},
			TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0, MaxRetries: 1},
		},
	})
	call := 0
	adj.adjudicateFn = func(context.Context, []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		call++
		return nil, errors.New("API error: status 500")
	}

	results, err := a.runner.AdjudicateTags(context.Background(), []analyzer.TagPairEvidence{{Query: "a", Target: "b"}})
	if err == nil {
		t.Fatal("AdjudicateTags() error = nil, want the persistent failure")
	}
	if results != nil {
		t.Errorf("AdjudicateTags() results = %v, want nil alongside the error", results)
	}
	adjAssertEqual(t, call, 2, "one retry at the runner budget means 1 + 1 attempts, never an admission second retry")
}

func TestApplyTagQuality_CreditErrorEscapes(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(context.Context, string, []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		return nil, creditExhausted()
	}
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "credit-quality-doc")

	analysis := &tools.ContentAnalysisResult{
		Tags:       []string{"resonance tunneling"},
		TagDetails: []analyzer.TagDetail{{Term: "resonance tunneling", Category: analyzer.TagCategoryTopic}},
	}
	kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{Analysis: analysis, DBNames: map[string]struct{}{}, ReducedText: "text", DocID: docID}, "")
	if err == nil {
		t.Fatal("credit exhaustion must escape ApplyTagQuality")
	}
	if _, ok := errors.AsType[*analyzer.InsufficientCreditsError](err); !ok {
		t.Errorf("error type = %T, want *analyzer.InsufficientCreditsError", err)
	}
	if kept != nil || decisions != nil {
		t.Errorf("ApplyTagQuality returned (%v, %v) alongside the error", kept, decisions)
	}
	adjAssertEqual(t, adj.qualityCall, 1, "credit errors are not retried")
}

func TestPlanIdentity_CreditErrorEscapes(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagAdjudicator", adj)
	adj.identityFn = func(context.Context, []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		return nil, creditExhausted()
	}

	outs, plan, decisions, err := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"buildings"},
		DBNames: map[string]struct{}{},
	}, "")
	if err == nil {
		t.Fatal("credit exhaustion must escape PlanIdentity")
	}
	if _, ok := errors.AsType[*analyzer.InsufficientCreditsError](err); !ok {
		t.Errorf("error type = %T, want *analyzer.InsufficientCreditsError", err)
	}
	if outs != nil || decisions != nil {
		t.Errorf("PlanIdentity returned (%v, %v) alongside the error", outs, decisions)
	}
	if len(plan.Registrations) != 0 {
		t.Errorf("registrations = %d, want none from an aborted plan", len(plan.Registrations))
	}
	adjAssertEqual(t, adj.identityCall, 1, "credit errors are not retried")
}

func TestIdentityAnswers_CreditErrorStopsRemainingBatches(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagAdjudicator", adj)
	adj.identityFn = func(context.Context, []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		return nil, creditExhausted()
	}

	// one candidate past the batch size so a surviving loop would attempt a
	// second batch after the dead account fails the first
	const n = identityBatchSize + 1
	candidates := make([]*identityCandidate, n)
	flagged := make(map[string]bool, n)
	for i := range candidates {
		name := fmt.Sprintf("building %d", i)
		candidates[i] = &identityCandidate{name: name, fold: name + "s"}
		flagged[name] = true
	}

	answers, err := a.identityAnswers(context.Background(), flagged, candidates, "")
	if err == nil {
		t.Fatal("credit exhaustion must escape identityAnswers")
	}
	if _, ok := errors.AsType[*analyzer.InsufficientCreditsError](err); !ok {
		t.Errorf("error type = %T, want *analyzer.InsufficientCreditsError", err)
	}
	if answers != nil {
		t.Errorf("answers = %v, want none alongside the error", answers)
	}
	adjAssertEqual(t, adj.identityCall, 1, "the dead account stops the batch loop after batch one")
}

func TestIdentityAnswers_PartialSalvage(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagAdjudicatorModel", "test-model")
	setUnexportedField(t, a.runner, "tagAdjudicator", adj)
	var buf bytes.Buffer
	a.logger = log.NewLoggerWithWriter(&buf)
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
		return results, &analyzer.IncompleteReplyError{Missing: []int{1}}
	}

	candidates := make([]*identityCandidate, 3)
	flagged := make(map[string]bool, 3)
	for i := range candidates {
		name := fmt.Sprintf("building %d", i)
		candidates[i] = &identityCandidate{name: name, fold: name + "s"}
		flagged[name] = true
	}

	answers, err := a.identityAnswers(context.Background(), flagged, candidates, "")
	if err != nil {
		t.Fatalf("identityAnswers() error = %v", err)
	}
	adjAssertEqual(t, adj.identityCall, 1, "an incomplete reply is not retried")
	if len(answers) != 2 {
		t.Fatalf("answers = %d entries, want the 2 the reply returned", len(answers))
	}
	salvaged, ok := answers["building 0"]
	if !ok {
		t.Fatal("the first candidate's answer was not salvaged")
	}
	adjAssertEqual(t, salvaged.FoldToBase, true, "the salvaged fold answer")
	adjAssertEqual(t, salvaged.model, "test-model", "the judge model recorded on the salvaged answer")
	if _, ok := answers["building 1"]; ok {
		t.Error("the missing candidate must stay unanswered so it remains provisional")
	}
	if _, ok := answers["building 2"]; !ok {
		t.Error("the last candidate's answer was not salvaged")
	}

	out := buf.String()
	if !strings.Contains(out, "<4>WARN") {
		t.Errorf("expected a WARN for the partial reply, got:\n%s", out)
	}
	if !strings.Contains(out, "partial reply") || !strings.Contains(out, "salvaged 2 of 3") {
		t.Errorf("expected the WARN to name the salvage counts, got:\n%s", out)
	}
}

func TestAdjudicateIdentityPairs_CreditErrorEscapes(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	adj.adjudicateFn = func(context.Context, []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		return nil, creditExhausted()
	}

	p := &identityPair{query: "democratic socialism", target: "social democracy"}
	err := a.adjudicateIdentityPairs(context.Background(), 0, []*identityPair{p}, "")
	if err == nil {
		t.Fatal("credit exhaustion must escape adjudicateIdentityPairs")
	}
	if _, ok := errors.AsType[*analyzer.InsufficientCreditsError](err); !ok {
		t.Errorf("error type = %T, want *analyzer.InsufficientCreditsError", err)
	}
	adjAssertEqual(t, p.decided, false, "the pair stays undecided")
	adjAssertEqual(t, adj.called, 1, "credit errors are not retried")
}

// TestDecomposeTags_StoreExistingPeriodIsFiatSkip pins the seed-bounded period policy: a
// seeded period is a store value applied whole — never judged, never decomposed, no parts alongside — and
// the unseeded period shapes are dropped by the emission-path time gate before the split gate sees them.
func TestDecomposeTags_StoreExistingPeriodIsFiatSkip(t *testing.T) {
	adj := &mockAdjudicator{partFn: partsDimensional, compoundFn: compoundsStatus(analyzer.TagCompoundComposition)}
	a, docID := newSplitAdjudicator(t, adj, nil)
	filter := analyzer.NewTagFilter(nil, nil, nil)
	ctx := context.Background()
	storeKeys := map[string]struct{}{tags.Key("20th century"): {}}

	got, rows, _, err := a.DecomposeTags(ctx, []string{"20th century"}, storeKeys, nil, filter, docID, "")
	if err != nil {
		t.Fatalf("DecomposeTags: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"20th century"}) {
		t.Errorf("DecomposeTags = %v, want the stored period kept whole", got)
	}
	if len(rows) != 0 {
		t.Errorf("composition rows = %+v, want none for a fiat store application", rows)
	}
	if adj.partCall != 0 || adj.compoundCall != 0 {
		t.Errorf("judge calls = %d/%d, want none for a store-existing period", adj.partCall, adj.compoundCall)
	}
}

// TestPlanIdentity_OrthographicVariantResolvesWithoutJudge pins the birth-time consultation of the pinned
// variant classes: an orthographic twin of a store name becomes a pair with no similarity band and no shape
// relation — the candidate is under the morphological proposer's length bound and shares no lemma — and the
// class resolves it with no judge call, so the twin never forks the vocabulary into two provisional names.
func TestPlanIdentity_OrthographicVariantResolvesWithoutJudge(t *testing.T) {
	// the candidate name is unique to this test, so no identity row another test leaves can answer its
	// cached pair and mask the pair generation
	a, _, adj := newTestAdjudicator(t)

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"color"},
		DBNames: map[string]struct{}{"colour": {}},
	}, "")

	adjAssertEqual(t, adj.called, 0, "a deterministic variant must not call the judge")
	if len(plan.Aliases) != 1 {
		t.Fatalf("aliases = %+v, want the twin aliased onto the lexically smaller variant", plan.Aliases)
	}
	adjAssertEqual(t, plan.Aliases[0].AliasName, "colour", "the store name is the loser")
	adjAssertEqual(t, plan.Aliases[0].Canonical, "color", "the lexically smaller variant wins")
	adjAssertEqual(t, plan.Aliases[0].RemoveExistingTag, true, "a store name that becomes an alias leaves its row")
	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Name, "color", "the candidate registers under its own name")
	adjAssertEqual(t, reg.Disposition, tags.DispositionRegister, "the candidate registers, not aliases")
	adjAssertEqual(t, reg.Provisional, false, "a decided variant pair leaves no pending registration")
	adjAssertEqual(t, len(plan.Evidence), 0, "a decided pair mints no pending evidence")
}

// TestPlanIdentity_TokenizationVariantResolvesWithoutJudge pins the same pinned-class consultation for
// the concatenation class: a concatenated tokenization twin of a live store name becomes a pair with
// no similarity band and no shape relation, resolves mechanically with no pair-judge call, and aliases
// the concatenated row onto the spaced store name. The single-name conventional-form judge still runs
// for the flagged candidate; the mock grants it, so the registration resolves without a pending hold.
func TestPlanIdentity_TokenizationVariantResolvesWithoutJudge(t *testing.T) {
	// the candidate name is unique to this test, so no identity row another test leaves can answer its
	// cached pair and mask the pair generation
	a, _, adj := newTestAdjudicator(t)
	adj.identityFn = func(_ context.Context, candidates []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
		results := make([]analyzer.TagIdentityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagIdentityResult{Index: i, FoldToBase: true, FoldPreservesDenotation: true, ConventionalForm: true}
		}
		return results, nil
	}

	_, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"afroamerican"},
		DBNames: map[string]struct{}{"afro american": {}},
	}, "")

	adjAssertEqual(t, adj.called, 0, "a deterministic variant must not call the pair judge")
	adjAssertEqual(t, len(plan.Aliases), 1, "the store row aliases onto the spaced form exactly once")
	adjAssertEqual(t, plan.Aliases[0].AliasName, "afroamerican", "the concatenated store row is the loser")
	adjAssertEqual(t, plan.Aliases[0].Canonical, "afro american", "the spaced form wins the tokenization pair")
	adjAssertEqual(t, plan.Aliases[0].RemoveExistingTag, false, "the emission-row loser has no store row to remove")
	if len(plan.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(plan.Registrations))
	}
	reg := plan.Registrations[0]
	adjAssertEqual(t, reg.Disposition, tags.DispositionAlias, "the concatenated name registers as an alias")
	adjAssertEqual(t, reg.Resolved, "afro american", "the alias resolves onto the pair winner")
	for _, row := range plan.Evidence {
		if row.Kind == tags.IdentityKindSameIntent {
			t.Errorf("evidence = %+v, want no pending same_intent row for a decided pair", row)
		}
	}
}

// TestPlanIdentity_StoreLoserRegistersAsPairAlias pins the loser-first registration order: a candidate
// that self-resolves against the store but loses a decided same-intent pair must register as an alias onto
// the winner, never as an apply onto its own row, because the plan's alias action deletes that row in the
// same transaction. The ranked band is what pairs the compound with the store name here, mirroring the
// emission path where the matcher's candidates never cross the suggestion bar.
func TestPlanIdentity_StoreLoserRegistersAsPairAlias(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	adj.adjudicateFn = func(_ context.Context, _ []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
		return []analyzer.TagVerdictResult{{
			Index:     0,
			Relation:  types.TagRelations.SameConcept,
			Canonical: types.TagDirectionQuery,
		}}, nil
	}

	outs, plan, _, _ := a.PlanIdentity(context.Background(), IdentityPlanInput{
		Names:   []string{"military organization", "military"},
		Ranked:  []matcher.RankResult{{Candidates: []matcher.Candidate{{Tag: "military", Similarity: 0.9}}}},
		DBNames: map[string]struct{}{"military": {}},
	}, "")

	var loser *tags.Registration
	for i := range plan.Registrations {
		if plan.Registrations[i].Input == "military" {
			loser = &plan.Registrations[i]
			break
		}
	}
	if loser == nil {
		t.Fatalf("no registration for the pair loser: %+v", plan.Registrations)
	}
	adjAssertEqual(t, loser.Disposition, tags.DispositionAlias, "the pair loser aliases onto the winner")
	adjAssertEqual(t, loser.Resolved, "military organization", "the loser resolves onto the pair winner")
	adjAssertEqual(t, loser.Name, "", "an alias registration carries no own name")

	if len(plan.Aliases) != 1 {
		t.Fatalf("aliases = %+v, want one action", plan.Aliases)
	}
	adjAssertEqual(t, plan.Aliases[0].AliasName, "military", "the store row is the loser")
	adjAssertEqual(t, plan.Aliases[0].Canonical, "military organization", "the winner is the canonical")
	adjAssertEqual(t, plan.Aliases[0].RemoveExistingTag, true, "a store name that becomes an alias leaves its row")

	winnerSeen := false
	for _, out := range outs {
		if out == "military" {
			t.Errorf("outputs = %v, want no standalone loser name", outs)
		}
		if out == "military organization" {
			winnerSeen = true
		}
	}
	if !winnerSeen {
		t.Errorf("outputs = %v, want the pair winner", outs)
	}
}

// TestDecomposeTags_TimeDesignationPartDropped pins the derived-parts time gate: an unseeded month is pruned
// from the fan, so the parts pass never judges the time question and the kept compound applies only the
// surviving segment alongside — while a month the store already holds is exempt and reaches the parts pass.
func TestDecomposeTags_TimeDesignationPartDropped(t *testing.T) {
	ctx := context.Background()

	t.Run("an unseeded month never reaches the parts pass", func(t *testing.T) {
		var judged []string
		adj := &mockAdjudicator{
			partFn: func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
				judged = append(judged, values...)
				return partsDimensional(context.Background(), values)
			},
			compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		filter := analyzer.NewTagFilter(nil, nil, nil)

		got, rows, _, err := a.DecomposeTags(ctx, []string{"october revolution"}, nil, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"october revolution", "revolution"}) {
			t.Errorf("DecomposeTags = %v, want the compound kept whole with revolution alongside", got)
		}
		if !reflect.DeepEqual(judged, []string{"revolution"}) {
			t.Errorf("parts pass judged %v, want only the non-time segments", judged)
		}
		if len(rows) != 1 {
			t.Fatalf("composition rows = %d, want 1", len(rows))
		}
		if rows[0].Disposition != tags.CompositionKeep {
			t.Errorf("Disposition = %s, want keep", rows[0].Disposition)
		}
		if !reflect.DeepEqual(rows[0].Parts, []string{"revolution"}) {
			t.Errorf("row Parts = %v, want only the surviving segment", rows[0].Parts)
		}
	})

	t.Run("a store-held month is exempt and judged", func(t *testing.T) {
		var judged []string
		adj := &mockAdjudicator{
			partFn: func(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
				judged = append(judged, values...)
				return partsDimensional(context.Background(), values)
			},
			compoundFn: compoundsStatus(analyzer.TagCompoundNamedUnit),
		}
		a, docID := newSplitAdjudicator(t, adj, nil)
		filter := analyzer.NewTagFilter(nil, nil, nil)
		storeKeys := map[string]struct{}{tags.Key("october"): {}}

		got, _, _, err := a.DecomposeTags(ctx, []string{"october revolution"}, storeKeys, nil, filter, docID, "")
		if err != nil {
			t.Fatalf("DecomposeTags: %v", err)
		}
		if !reflect.DeepEqual(got, []string{"october revolution", "october", "revolution"}) {
			t.Errorf("DecomposeTags = %v, want the exempt month judged and applied alongside", got)
		}
		if !reflect.DeepEqual(judged, []string{"october", "revolution", "october revolution"}) {
			t.Errorf("parts pass judged %v, want the whole fan including the exempt month", judged)
		}
	})
}

// TestApplyTagQuality_ForceDefer pins the language guard's gate contract: a value the
// translation pass could not resolve stays on the document under a defer decision with its own reason so
// the review queue sees it, and it never reaches a judge — a foreign value can be neither admitted nor
// rejected while it waits for review.
func TestApplyTagQuality_ForceDefer(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		results := make([]analyzer.TagQualityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        true,
				NotFormGenre:  true,
			}
		}
		return results, nil
	}
	adj.partFn = partsDimensional
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "force-defer-doc")

	analysis := &tools.ContentAnalysisResult{
		Tags:       []string{"movimiento social"},
		TagDetails: []analyzer.TagDetail{{Term: "movimiento social", Category: analyzer.TagCategoryTopic}},
	}
	kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{
		Analysis:    analysis,
		DBNames:     map[string]struct{}{},
		ReducedText: "text",
		DocID:       docID,
		ForceDefer:  map[string]struct{}{"movimiento social": {}},
	}, "")
	if err != nil {
		t.Fatalf("ApplyTagQuality() error = %v", err)
	}
	adjAssertEqual(t, len(kept), 1, "a held value stays on the document")
	adjAssertEqual(t, kept[0], "movimiento social", "the held value")

	decision, ok := decisions["movimiento social"]
	if !ok {
		t.Fatal("the held value needs a decision so the review queue sees it")
	}
	adjAssertEqual(t, decision.Outcome, tags.AdmissionDefer, "decision outcome")
	adjAssertEqual(t, decision.Reason, reasonLanguageReview, "decision reason")
	adjAssertEqual(t, adj.qualityCall, 0, "a held value never reaches the rubric")
	adjAssertEqual(t, adj.partCall, 0, "a held value never reaches the parts pass")
}

// TestApplyTagQuality_MissingPartsVerdictDefers pins the abstain contract of the single dimension owner:
// when the parts pass returns no verdict the gate defers instead of stamping a fabricated
// false. With one genuine rubric failure a fabricated dimension would corroborate into a reject, turning a
// parts-judge outage into a drop.
func TestApplyTagQuality_MissingPartsVerdictDefers(t *testing.T) {
	a, q, adj := newTestAdjudicator(t)
	setUnexportedField(t, a.runner, "tagQualityJudgeModel", "judge-model")
	setUnexportedField(t, a.runner, "tagQualityJudge", adj)
	adj.qualityFn = func(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
		results := make([]analyzer.TagQualityResult, len(candidates))
		for i := range candidates {
			results[i] = analyzer.TagQualityResult{
				Index:         i,
				SubjectMatter: true,
				PersonClass:   types.PersonClassNotPerson,
				Atomic:        false,
				NotFormGenre:  true,
			}
		}
		return results, nil
	}
	// no partFn: the parts pass hands back no verdicts, the outage the abstain path must absorb
	ctx := context.Background()
	docID, _ := database.CreateTestDocument(t, q, "missing-dimension-doc")

	analysis := &tools.ContentAnalysisResult{
		Tags:       []string{"resonant fields"},
		TagDetails: []analyzer.TagDetail{{Term: "resonant fields", Category: analyzer.TagCategoryTopic}},
	}
	kept, decisions, err := a.ApplyTagQuality(ctx, TagQualityInput{
		Analysis:    analysis,
		DBNames:     map[string]struct{}{},
		ReducedText: "text",
		DocID:       docID,
	}, "")
	if err != nil {
		t.Fatalf("ApplyTagQuality() error = %v", err)
	}
	adjAssertEqual(t, len(kept), 1, "an abstained verdict keeps the value")
	decision, ok := decisions["resonant fields"]
	if !ok {
		t.Fatal("the judged value needs a decision")
	}
	adjAssertEqual(t, decision.Outcome, tags.AdmissionDefer, "outcome defers rather than rejects")
	adjAssertEqual(t, decision.Reason, tags.ReasonJudgeDefer, "the abstention is why it deferred")
	adjAssertEqual(t, adj.qualityCall, 1, "the rubric still ran")
}

// TestResolveLanguages pins the language guard's rewrite: detected foreign values are
// replaced in place by their judged English canonical form — including the tag details the category
// feature reads — an already-English value and a store-existing value pass through untouched, and a value
// the judge could not resolve stays in the pending set the gate holds for review.
func TestResolveLanguages(t *testing.T) {
	a, _, adj := newTestAdjudicator(t)
	adj.translationFn = func(_ context.Context, values []string) ([]analyzer.TagTranslationResult, error) {
		results := make([]analyzer.TagTranslationResult, len(values))
		for i, v := range values {
			results[i] = analyzer.TagTranslationResult{Index: i, Translation: v}
			switch v {
			case "filosofia":
				results[i].Translation = "philosophy"
			case "19 век":
				results[i].Translation = "19th century"
			case "movimiento social":
				results[i].Defer = true
			}
		}
		return results, nil
	}

	analysis := &tools.ContentAnalysisResult{
		Tags: []string{"filosofia", "machine learning", "19 век", "movimiento social", "estado social"},
		TagDetails: []analyzer.TagDetail{
			{Term: "filosofia", Category: analyzer.TagCategoryTopic},
			{Term: "machine learning", Category: analyzer.TagCategoryTopic},
		},
	}
	storeKeys := map[string]struct{}{tags.Key("estado social"): {}}

	pending, err := a.ResolveLanguages(context.Background(), analysis, storeKeys, "")
	if err != nil {
		t.Fatalf("ResolveLanguages() error = %v", err)
	}

	want := []string{"philosophy", "machine learning", "19th century", "movimiento social", "estado social"}
	if !reflect.DeepEqual(analysis.Tags, want) {
		t.Errorf("tags = %v, want %v", analysis.Tags, want)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %v, want only the unresolved value", pending)
	}
	if _, ok := pending["movimiento social"]; !ok {
		t.Errorf("pending = %v, want the abstained value held for review", pending)
	}
	if analysis.TagDetails[0].Term != "philosophy" {
		t.Errorf("tag detail = %q, want the rewritten English form", analysis.TagDetails[0].Term)
	}
	if analysis.TagDetails[1].Term != "machine learning" {
		t.Errorf("tag detail = %q, want an English value untouched", analysis.TagDetails[1].Term)
	}
	adjAssertEqual(t, adj.translationCall, 1, "one batch carries every flagged value")
}

// TestOutputByInput pins the contract the enricher's composition part rewrite and RenameTagDetails read:
// an alias action resolves its loser onto the canonical the store applies, a registration outranks it
// when both name the same key, and an entry missing a name or a target contributes nothing.
func TestOutputByInput(t *testing.T) {
	tests := []struct {
		name string
		plan tags.Plan
		want map[string]string
	}{
		{
			name: "an alias alone maps its loser onto the canonical",
			plan: tags.Plan{Aliases: []tags.AliasAction{{AliasName: "States", Canonical: "state"}}},
			want: map[string]string{"states": "state"},
		},
		{
			name: "a registration keeps a key an alias also names",
			plan: tags.Plan{
				Registrations: []tags.Registration{{Input: "States", Name: "states"}},
				Aliases:       []tags.AliasAction{{AliasName: "States", Canonical: "state"}},
			},
			want: map[string]string{"states": "states"},
		},
		{
			name: "an entry missing a name or a target adds nothing",
			plan: tags.Plan{Aliases: []tags.AliasAction{
				{AliasName: "", Canonical: "state"},
				{AliasName: "States", Canonical: ""},
			}},
			want: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := OutputByInput(tt.plan)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("OutputByInput() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestJudgeCompounds_RowContract pins the shared judgment seam the emission gate's DecomposeTags and the
// stored-compound sweep both read: one row per candidate in candidate order, a split row carrying its
// components, a keep row carrying the parts applied alongside, and no document on the rows — the emission
// path stamps its own document, the sweep's stay NULL.
func TestJudgeCompounds_RowContract(t *testing.T) {
	ctx := context.Background()
	filter := analyzer.NewTagFilter(nil, nil, nil)

	t.Run("a split row carries its components", func(t *testing.T) {
		a, _ := newSplitAdjudicator(t, &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
		}, nil)

		rows, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("rows = %d, want 1", len(rows))
		}
		row := rows[0]
		if row.Candidate != "machine learning" {
			t.Errorf("Candidate = %q, want the candidate as asked", row.Candidate)
		}
		if row.Disposition != tags.CompositionSplit {
			t.Errorf("Disposition = %s, want split", row.Disposition)
		}
		if !reflect.DeepEqual(row.Parts, []string{"machine", "learning"}) {
			t.Errorf("Parts = %v, want the split's components", row.Parts)
		}
		if row.CriteriaVersion != analyzer.TagSplitVersion {
			t.Errorf("CriteriaVersion = %q, want %q", row.CriteriaVersion, analyzer.TagSplitVersion)
		}
		if row.DocumentID != 0 {
			t.Errorf("DocumentID = %d, want 0: the rows carry no document", row.DocumentID)
		}
		if row.Reconstructible == nil {
			t.Error("Reconstructible is nil; the journal distinguishes an absent reading from a computed false")
		}
	})

	t.Run("a keep row carries the parts applied alongside, and rows follow candidate order", func(t *testing.T) {
		a, _ := newSplitAdjudicator(t, &mockAdjudicator{
			partFn:     partsDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundNoDimension),
		}, nil)
		candidates := []string{"machine learning", "mexican revolution"}
		wantAlongside := [][]string{{"machine", "learning"}, {"mexican", "revolution"}}

		rows, err := a.JudgeCompounds(ctx, candidates, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		if len(rows) != len(candidates) {
			t.Fatalf("rows = %d, want one per candidate", len(rows))
		}
		for i, row := range rows {
			if row.Candidate != candidates[i] {
				t.Errorf("rows[%d].Candidate = %q, want %q: the sweep reads rows by position", i, row.Candidate, candidates[i])
			}
			if row.Disposition != tags.CompositionKeep {
				t.Errorf("rows[%d].Disposition = %s, want keep", i, row.Disposition)
			}
			if !reflect.DeepEqual(row.Parts, wantAlongside[i]) {
				t.Errorf("rows[%d].Parts = %v, want the parts applied alongside %v", i, row.Parts, wantAlongside[i])
			}
			if row.DocumentID != 0 {
				t.Errorf("rows[%d].DocumentID = %d, want 0", i, row.DocumentID)
			}
		}
	})
}

// partsMachineNotDimensional answers the parts pass with "machine" withheld and every other word granted,
// which under a composition reading is the disagreement shape the arbiter arbitrates.
func partsMachineNotDimensional(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	results := make([]analyzer.TagPartResult, len(values))
	for i, value := range values {
		results[i] = analyzer.TagPartResult{Index: i, Dimensional: value != "machine"}
	}
	return results, nil
}

// TestJudgeCompounds_ConflictArbitration pins the arbiter's contract on the disagreeing compound: a decided
// action rewrites the row's reason and disposition, a defer or an unavailable arbiter leaves the
// conflicting_evidence hold standing, a credit error escapes so the batch pauses, and the arbiter sees only
// the candidates that actually disagree.
func TestJudgeCompounds_ConflictArbitration(t *testing.T) {
	ctx := context.Background()
	filter := analyzer.NewTagFilter(nil, nil, nil)
	conflictFixture := func(t *testing.T, fn func(context.Context, []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error)) (*Adjudicator, *mockAdjudicator) {
		t.Helper()
		adj := &mockAdjudicator{
			partFn:     partsMachineNotDimensional,
			compoundFn: compoundsStatus(analyzer.TagCompoundComposition),
			conflictFn: fn,
		}
		a, _ := newSplitAdjudicator(t, adj, nil)
		return a, adj
	}

	t.Run("a decided keep rewrites the row", func(t *testing.T) {
		a, _ := conflictFixture(t, func(_ context.Context, _ []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
			return []analyzer.TagConflictResult{{Index: 0, Action: analyzer.TagConflictKeep}}, nil
		})
		rows, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		row := rows[0]
		if row.Disposition != tags.CompositionKeep {
			t.Errorf("Disposition = %s, want keep", row.Disposition)
		}
		if row.Reason != tags.CompositionReasonConflictArbitrated {
			t.Errorf("Reason = %q, want the arbitration reason", row.Reason)
		}
	})

	t.Run("a decided split rewrites the row to a split", func(t *testing.T) {
		a, _ := conflictFixture(t, func(_ context.Context, _ []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
			return []analyzer.TagConflictResult{{Index: 0, Action: analyzer.TagConflictSplit}}, nil
		})
		rows, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		row := rows[0]
		if row.Disposition != tags.CompositionSplit {
			t.Errorf("Disposition = %s, want split", row.Disposition)
		}
		if row.Reason != tags.CompositionReasonConflictArbitrated {
			t.Errorf("Reason = %q, want the arbitration reason", row.Reason)
		}
		if !reflect.DeepEqual(row.Parts, []string{"machine", "learning"}) {
			t.Errorf("Parts = %v, want the split's components", row.Parts)
		}
	})

	t.Run("a defer leaves the conflicting hold standing", func(t *testing.T) {
		a, _ := conflictFixture(t, func(_ context.Context, _ []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
			return []analyzer.TagConflictResult{{Index: 0, Action: analyzer.TagConflictDefer}}, nil
		})
		rows, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		row := rows[0]
		if row.Disposition != tags.CompositionKeep {
			t.Errorf("Disposition = %s, want keep", row.Disposition)
		}
		if row.Reason != tags.CompositionReasonConflictingEvidence {
			t.Errorf("Reason = %q, want the conflicting-evidence hold", row.Reason)
		}
	})

	t.Run("an unavailable arbiter leaves the conflicting hold standing", func(t *testing.T) {
		a, _ := conflictFixture(t, nil)
		rows, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		if rows[0].Reason != tags.CompositionReasonConflictingEvidence {
			t.Errorf("Reason = %q, want the conflicting-evidence hold", rows[0].Reason)
		}
	})

	t.Run("a credit error escapes so the batch pauses", func(t *testing.T) {
		a, _ := conflictFixture(t, func(_ context.Context, _ []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
			return nil, &analyzer.InsufficientCreditsError{Provider: "test", HTTPStatus: 402}
		})
		if _, err := a.JudgeCompounds(ctx, []string{"machine learning"}, nil, nil, filter, 0, ""); err == nil {
			t.Fatal("JudgeCompounds returned nil error on credit exhaustion, want the error to escape")
		}
	})

	t.Run("only the disagreeing candidate reaches the arbiter", func(t *testing.T) {
		var asked []analyzer.TagConflictCandidate
		a, _ := conflictFixture(t, func(_ context.Context, candidates []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
			asked = candidates
			return nil, nil
		})
		candidates := []string{"machine learning", "mexican revolution"}
		rows, err := a.JudgeCompounds(ctx, candidates, nil, nil, filter, 0, "")
		if err != nil {
			t.Fatalf("JudgeCompounds: %v", err)
		}
		if len(asked) != 1 || asked[0].Compound != "machine learning" {
			t.Errorf("arbiter asked %+v, want only the disagreeing compound", asked)
		}
		if rows[1].Reason == tags.CompositionReasonConflictArbitrated {
			t.Errorf("the agreeing compound's row carries the arbitration reason; the arbiter must not touch it")
		}
		if rows[1].Disposition != tags.CompositionSplit {
			t.Errorf("the agreeing compound's disposition = %s, want the unarbitrated split", rows[1].Disposition)
		}
	})
}

// TestConjunctionComponents pins the adjudicator-free decomposition the emission fallback and the sweep
// share: only an explicit coordination splits, each segment folds onto its store anchor, and a name whose
// survivors fail the component bounds reports nil rather than splitting into junk.
func TestConjunctionComponents(t *testing.T) {
	filter := analyzer.NewTagFilter(nil, nil, nil)
	promotedNames := tags.StoreNames([]string{"chile", "revolution"})
	liveNames := map[string]struct{}{"chile": {}, "revolution": {}}

	cases := []struct {
		name      string
		candidate string
		want      []string
	}{
		{"a conjunction folds each segment onto its store anchor", "chilean and revolution", []string{"chile", "revolution"}},
		{"a plain compound is not a coordination", "russian history", nil},
		{"survivors over the component bound report nil", "one two three four and five six seven eight", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ConjunctionComponents(tc.candidate, promotedNames, liveNames, filter)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ConjunctionComponents(%q) = %v, want %v", tc.candidate, got, tc.want)
			}
		})
	}
}
