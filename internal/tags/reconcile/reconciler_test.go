package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/tags/policy"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

func TestSumReassigned(t *testing.T) {
	tests := []struct {
		name    string
		entries []PairEntry
		want    int64
	}{
		{name: "nil", entries: nil, want: 0},
		{name: "empty", entries: []PairEntry{}, want: 0},
		{
			name:    "mixed",
			entries: []PairEntry{{Reassigned: 3}, {Reassigned: 0}, {Reassigned: 7}},
			want:    10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sumReassigned(tt.entries); got != tt.want {
				t.Errorf("sumReassigned() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestReasonSuffix(t *testing.T) {
	if got := reasonSuffix(""); got != "" {
		t.Errorf("reasonSuffix(\"\") = %q, want \"\"", got)
	}
	if got := reasonSuffix("auto_replace"); got != " reason=auto_replace" {
		t.Errorf("reasonSuffix(\"auto_replace\") = %q", got)
	}
}

func TestPairEntryJSON(t *testing.T) {
	t.Run("fields present when non-zero", func(t *testing.T) {
		e := PairEntry{Query: "a", Target: "b", Reassigned: 5, Reason: "adjudicated", CreatesTag: true}
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m["reason"] != "adjudicated" {
			t.Errorf("reason = %v, want adjudicated", m["reason"])
		}
		if m["creates_tag"] != true {
			t.Errorf("creates_tag = %v, want true", m["creates_tag"])
		}
	})

	t.Run("reason omitted when zero, creates_tag always emitted", func(t *testing.T) {
		e := PairEntry{Query: "a", Target: "b", Reassigned: 5}
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if _, ok := m["reason"]; ok {
			t.Error("reason should be omitted when empty")
		}
		v, ok := m["creates_tag"]
		if !ok {
			t.Fatal("creates_tag must always be emitted — omitting false breaks the web classifier")
		}
		if v != false {
			t.Errorf("creates_tag = %v, want false", v)
		}
	})

	t.Run("backward compatible", func(t *testing.T) {
		// Old persisted reports lack reason/creates_tag; unmarshaling must not break.
		raw := []byte(`{"query":"x","target":"y","reassigned":3}`)
		var e PairEntry
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		if e.Reason != "" || e.CreatesTag {
			t.Errorf("defaults wrong: reason=%q creates_tag=%v", e.Reason, e.CreatesTag)
		}
	})
}

func TestResolvePlannedKeepFlipsHappyPath(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}
	report := &Report{Skips: map[string]int{}}

	entries := []*entry{
		{query: "a", target: "b", docIDs: []int64{1, 2}, reason: "auto_replace", queryMissing: true},
		{query: "c", target: "d", docIDs: []int64{3}, reason: "adjudicated", queryMissing: false},
	}
	r.resolvePlannedKeepFlips(context.Background(), entries, report)

	if len(report.PlannedKeepFlips) != 2 {
		t.Fatalf("PlannedKeepFlips = %d, want 2", len(report.PlannedKeepFlips))
	}
	if report.Flips.ToKeep != 2 {
		t.Errorf("Flips.ToKeep = %d, want 2", report.Flips.ToKeep)
	}

	e0 := report.PlannedKeepFlips[0]
	if e0.Reassigned != 2 || e0.Reason != "auto_replace" || !e0.CreatesTag {
		t.Errorf("entry[0] = %+v", e0)
	}

	e1 := report.PlannedKeepFlips[1]
	if e1.Reassigned != 1 || e1.Reason != "adjudicated" || e1.CreatesTag {
		t.Errorf("entry[1] = %+v", e1)
	}
}

func TestResolvePlannedKeepFlipsStatsError(t *testing.T) {
	// Use a sql.DB with an invalid DSN so TagPairEvidenceStats fails.
	db, err := sql.Open("pgx", "postgres://invalid:invalid@localhost:0/invalid")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	client := database.NewClient(db)

	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}
	report := &Report{Skips: map[string]int{}}

	// Entries with no docIDs — forces the stats lookup path.
	entries := []*entry{
		{query: "x", target: "y", reason: "negation_guard", queryMissing: true},
		{query: "p", target: "q", reason: "shared_token_guard", queryMissing: false},
	}
	r.resolvePlannedKeepFlips(context.Background(), entries, report)

	// Both entries must be kept (not dropped) with reassigned=0.
	if len(report.PlannedKeepFlips) != 2 {
		t.Fatalf("PlannedKeepFlips = %d, want 2 (stats error must not drop entries)", len(report.PlannedKeepFlips))
	}
	if report.Flips.ToKeep != 2 {
		t.Errorf("Flips.ToKeep = %d, want 2", report.Flips.ToKeep)
	}

	e0 := report.PlannedKeepFlips[0]
	if e0.Reassigned != 0 || e0.Reason != "negation_guard" || !e0.CreatesTag {
		t.Errorf("entry[0] = %+v", e0)
	}

	e1 := report.PlannedKeepFlips[1]
	if e1.Reassigned != 0 || e1.Reason != "shared_token_guard" || e1.CreatesTag {
		t.Errorf("entry[1] = %+v", e1)
	}
}

func TestKeepFlipOutcomeOf(t *testing.T) {
	tests := []struct {
		name         string
		queryMissing bool
		documents    int64
		want         keepFlipOutcome
	}{
		{name: "creates with documents", queryMissing: true, documents: 3, want: keepFlipCreatedWithDocs},
		{name: "creates without documents", queryMissing: true, documents: 0, want: keepFlipCreatedNoDocs},
		{name: "moves with documents", queryMissing: false, documents: 3, want: keepFlipMovedWithDocs},
		{name: "moves without documents", queryMissing: false, documents: 0, want: keepFlipMovedNoDocs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &entry{queryMissing: tt.queryMissing}
			if got := keepFlipOutcomeOf(e, tt.documents); got != tt.want {
				t.Errorf("keepFlipOutcomeOf() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLogKeepFlipResultBranches(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}

	// Smoke-test the four branches; logger is discard, so we only verify no panic.
	e := &entry{query: "a", target: "b", queryMissing: true}
	r.logKeepFlipResult(e, 5)
	r.logKeepFlipResult(e, 0)

	e.queryMissing = false
	r.logKeepFlipResult(e, 5)
	r.logKeepFlipResult(e, 0)
}

func TestLogPlannedKeepFlipBranches(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}

	// Smoke-test the four branches; logger is discard, so we only verify no panic.
	e := &entry{query: "a", target: "b", queryMissing: true, reason: "auto_replace"}
	r.logPlannedKeepFlip(e, 5)
	r.logPlannedKeepFlip(e, 0)

	e.queryMissing = false
	e.reason = "adjudicated"
	r.logPlannedKeepFlip(e, 5)
	r.logPlannedKeepFlip(e, 0)
}

func TestLogSummaryReportOnly(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}
	report := Report{
		ReportOnly: true,
		Worklist:   WorklistCounts{Stale: 3, Unjudged: 2, Drifted: 1, Aged: 4},
		Judged:     5,
		Flips:      FlipCounts{ToAlias: 1, ToKeep: 2},
		PlannedAliases: []PairEntry{
			{Reassigned: 10},
		},
		PlannedKeepFlips: []PairEntry{
			{Reassigned: 3, CreatesTag: true},
			{Reassigned: 0, CreatesTag: true},
		},
		Skips:  map[string]int{"below_floor": 4},
		Capped: 1,
	}
	// Should not panic.
	r.logSummary(report)
}

func TestLogSummaryApplied(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}
	report := Report{
		Worklist: WorklistCounts{Stale: 2},
		Judged:   2,
		Flips:    FlipCounts{ToKeep: 1},
		Aliases:  []PairEntry{{Reassigned: 7}},
		RetagEntries: []PairEntry{
			{Reassigned: 3, Reason: "adjudicated", CreatesTag: true},
		},
		Skips: map[string]int{},
	}
	// Should not panic.
	r.logSummary(report)
}

func TestEntryReasonField(t *testing.T) {
	// Verify the reason field is carried on entries through the entry struct.
	e := &entry{
		query:        "x",
		target:       "y",
		reason:       "auto_replace",
		queryMissing: true,
	}
	if e.reason != "auto_replace" {
		t.Errorf("reason = %q, want auto_replace", e.reason)
	}
	if !e.queryMissing {
		t.Error("queryMissing should be true")
	}
}

func TestBuildCompoundWorklist(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}
	allTags := []database.Tag{
		{ID: 1, Name: "supply and demand"},
		{ID: 2, Name: "physics"},
		{ID: 3, Name: "capitalism vs socialism"},
		{ID: 4, Name: "and"},
		{ID: 5, Name: "rock or roll"},
	}
	tagCounts := map[string]int64{
		"supply and demand":       10,
		"capitalism vs socialism": 5,
		"rock or roll":            3,
	}

	entries := r.buildCompoundWorklist(ctx, allTags, tagCounts, &Report{Skips: map[string]int{}})

	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}

	// ordered by live mass descending
	if entries[0].name != "supply and demand" {
		t.Errorf("[0].name = %q, want supply and demand", entries[0].name)
	}
	if entries[1].name != "capitalism vs socialism" {
		t.Errorf("[1].name = %q, want capitalism vs socialism", entries[1].name)
	}
	if entries[2].name != "rock or roll" {
		t.Errorf("[2].name = %q, want rock or roll", entries[2].name)
	}

	if entries[0].docCount != 10 {
		t.Errorf("[0].docCount = %d, want 10", entries[0].docCount)
	}
	if entries[1].docCount != 5 {
		t.Errorf("[1].docCount = %d, want 5", entries[1].docCount)
	}
	if entries[2].docCount != 3 {
		t.Errorf("[2].docCount = %d, want 3", entries[2].docCount)
	}
}

func TestBuildCompoundWorklist_IncludesEveryCompound(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}
	allTags := []database.Tag{
		{ID: 1, Name: "physics"},
		{ID: 2, Name: "machine learning"},
	}
	entries := r.buildCompoundWorklist(ctx, allTags, nil, &Report{Skips: map[string]int{}})
	if len(entries) != 1 || entries[0].name != "machine learning" {
		t.Errorf("entries = %v, want the non-conjunction compound machine learning", entries)
	}
}

// TestBuildCompoundWorklist_OperatorRulePartsWin pins the sweep's rule authority: a stored compound
// carrying a recorded operator rule is queued to apply the operator's parts even with no journal row under
// the current criteria version, and the opening gate sees the same work — a criteria bump cannot re-judge
// the row into a keep while emissions keep substituting the rule's parts.
func TestBuildCompoundWorklist_OperatorRulePartsWin(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}

	candidate := tags.StoredName("machine learning")
	if err := client.Queries.UpsertTagOperatorSplit(ctx, database.UpsertTagOperatorSplitParams{
		Candidate: candidate,
		Parts:     []string{"machine", "learning"},
	}); err != nil {
		t.Fatalf("seed operator rule: %v", err)
	}
	t.Cleanup(func() {
		if _, err := client.Queries.DeleteTagOperatorSplit(ctx, candidate); err != nil {
			t.Errorf("cleanup operator rule: %v", err)
		}
	})
	tagID := database.MustCreateTag(t, client.Queries, "machine learning")
	t.Cleanup(func() {
		if err := client.Queries.DeleteTag(ctx, tagID); err != nil {
			t.Errorf("cleanup tag: %v", err)
		}
	})

	entries := r.buildCompoundWorklist(ctx, []database.Tag{{ID: tagID, Name: "machine learning"}}, nil, &Report{Skips: map[string]int{}})
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	entry := entries[0]
	if !entry.split || entry.reason != "operator" || !entry.pendingApply {
		t.Errorf("entry = %+v, want a pending operator split", entry)
	}
	wantParts := []string{"machine", "learning"}
	if len(entry.components) != len(wantParts) {
		t.Fatalf("components = %v, want the operator's parts %v", entry.components, wantParts)
	}
	for i := range wantParts {
		if entry.components[i] != wantParts[i] {
			t.Errorf("components = %v, want %v", entry.components, wantParts)
		}
	}

	due, err := r.hasCompoundWork(ctx)
	testutil.AssertNoError(t, err, "probe compound work")
	if !due {
		t.Error("hasCompoundWork = false, the rule carrier must count as due work")
	}
}

func TestSampleNamesSuffix(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		want  string
	}{
		{"few", []string{"alpha", "beta"}, ": alpha, beta"},
		{"exactly five", []string{"a", "b", "c", "d", "e"}, ": a, b, c, d, e"},
		{"truncated at six", []string{"a", "b", "c", "d", "e", "f"}, ": a, b, c, d, e, …"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sampleNamesSuffix(tt.names)
			if got != tt.want {
				t.Errorf("sampleNamesSuffix() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLogDeletedTagKeepFlip(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}
	e := &entry{query: "removed", target: "kept"}

	// blocked: no panic.
	r.logDeletedTagKeepFlip(e)
}

// TestApplyKeepFlip_ZeroDocsCreatesNoTag guards the §3.2 ordering fix: when
// there are no documents linking the query→target pair, applyKeepFlip must
// return early without creating the query tag. This prevents the reconciler
// from polluting the tag store with unattributed names.
func TestApplyKeepFlip_ZeroDocsCreatesNoTag(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })

	tagSvc := curation.NewTag(client, testutil.NewTestLogger(), testutil.NewMockEmbedder())

	r := &Reconciler{
		client: client,
		tag:    tagSvc,
		logger: testutil.NewTestLogger(),
	}

	// Seed a target tag so tagByName succeeds.
	database.MustCreateTag(t, client.Queries, "keepflip zero target")

	e := &entry{
		query:  "keepflip zero query",
		target: "keepflip zero target",
		docIDs: nil, // empty: DocumentIDsForPairs would return nothing
	}
	blocklist := make(map[string]struct{})

	repointed, skipped, err := r.applyKeepFlip(ctx, e, blocklist)
	if err != nil {
		t.Fatalf("applyKeepFlip: %v", err)
	}
	if skipped {
		t.Fatal("applyKeepFlip must not be skipped for a non-blocked query")
	}
	if repointed != 0 {
		t.Fatalf("repointed = %d, want 0", repointed)
	}

	// The query tag must NOT have been created.
	_, err = client.Queries.GetTagByName(ctx, "keepflip zero query")
	if err == nil {
		t.Fatal("zero-docs keep-flip must not create a tag in the database")
	}
}

// TestReportJSONKeys pins the report wire keys the tags page parses: the alias vocabulary and no
// leftover of the retired merge one.
func TestReportJSONKeys(t *testing.T) {
	raw, err := json.Marshal(Report{
		Aliases:        []PairEntry{{Query: "a", Target: "b"}},
		PlannedAliases: []PairEntry{{Query: "c", Target: "d"}},
		Flips:          FlipCounts{ToAlias: 1, ToKeep: 2},
	})
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	for _, key := range []string{"aliases", "planned_aliases", "flips", "retags"} {
		if _, ok := wire[key]; !ok {
			t.Errorf("report JSON missing %q: %s", key, raw)
		}
	}
	flips, ok := wire["flips"].(map[string]any)
	if !ok {
		t.Fatalf("flips is not an object: %s", raw)
	}
	if _, ok := flips["to_alias"]; !ok {
		t.Errorf("flips JSON missing to_alias: %s", raw)
	}
	for _, retired := range []string{"merges", "planned_merges"} {
		if _, ok := wire[retired]; ok {
			t.Errorf("report JSON carries the retired key %q: %s", retired, raw)
		}
	}
	if _, ok := flips["to_merge"]; ok {
		t.Errorf("flips JSON carries the retired key to_merge: %s", raw)
	}
}

// TestApplyAliasFlips_AppliesAndTalliesSkips pins the batched flip seam: an applied action reports the
// plan's real re-pointed count and records its verdict, while a skipped action only tallies.
func TestApplyAliasFlips_AppliesAndTalliesSkips(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })

	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, testutil.NewTestLogger(), testutil.NewMockEmbedder()),
		logger: testutil.NewTestLogger(),
	}

	database.MustCreateTag(t, client.Queries, "aliasflip canonical")
	loserID := database.MustCreateTag(t, client.Queries, "aliasflip loser")
	doc := database.CreateUniqueDocument(t, client.Queries, "aliasflip-doc")
	database.MustAddDocumentTag(t, client.Queries, doc, loserID)
	testutil.AssertNoError(t, client.Queries.UpsertDeletedTag(ctx, database.UpsertDeletedTagParams{
		Name: "aliasflip blocked",
		Kind: curation.DeletedTagKindBlocked,
	}), "seed the blocklist")

	report := &Report{Skips: map[string]int{}}
	r.applyAliasFlips(ctx, []*entry{
		{
			query:        "aliasflip loser",
			target:       "aliasflip canonical",
			documentID:   doc,
			freshVerdict: types.TagVerdicts.Variant,
			freshModel:   "test",
		},
		{
			query:        "aliasflip blocked",
			target:       "aliasflip canonical",
			documentID:   doc,
			freshVerdict: types.TagVerdicts.Variant,
			freshModel:   "test",
		},
	}, report)

	testutil.AssertEqual(t, report.Flips.ToAlias, 1, "only the applicable action counts as an alias")
	testutil.AssertEqual(t, len(report.Aliases), 1, "one alias entry")
	testutil.AssertEqual(t, report.Aliases[0].Reassigned, int64(1), "the entry carries the plan's re-pointed count")
	testutil.AssertEqual(t, report.Skips["alias_skip"], 1, "the blocked action is tallied as a skip")

	if _, err := client.Queries.GetTagAliasByName(ctx, "aliasflip loser"); err != nil {
		t.Fatalf("the applicable pair must alias: %v", err)
	}
	if _, err := client.Queries.GetTagAliasByName(ctx, "aliasflip blocked"); err == nil {
		t.Error("a blocklisted name must never become an alias")
	}

	if rows := latestVerdictsForPair(ctx, t, client, "aliasflip loser", "aliasflip canonical"); len(rows) != 1 {
		t.Errorf("the applied action must record its verdict, got %d rows", len(rows))
	}
	if rows := latestVerdictsForPair(ctx, t, client, "aliasflip blocked", "aliasflip canonical"); len(rows) != 0 {
		t.Errorf("a skipped action must leave no verdict behind, got %d rows", len(rows))
	}
}

// TestApplyKeepFlip_WithdrawsAlias pins the withdrawal: a pair previously collapsed onto the target
// gets its alias removed and its name recreated with the documents back on it, while an alias onto
// another canonical is left alone.
func TestApplyKeepFlip_WithdrawsAlias(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	t.Cleanup(func() { client.DB().Close() })

	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, testutil.NewTestLogger(), testutil.NewMockEmbedder()),
		logger: testutil.NewTestLogger(),
	}

	targetID := database.MustCreateTag(t, client.Queries, "withdraw target")
	if _, err := client.Queries.InsertTagAlias(ctx, database.InsertTagAliasParams{
		AliasName:      "withdraw query",
		CanonicalTagID: targetID,
		RuleSetVersion: tags.IdentityRuleSetVersion,
	}); err != nil {
		t.Fatalf("seed the collapse: %v", err)
	}
	doc := database.CreateUniqueDocument(t, client.Queries, "withdraw-doc")
	database.MustAddDocumentTag(t, client.Queries, doc, targetID)

	repointed, skipped, err := r.applyKeepFlip(ctx, &entry{
		query:        "withdraw query",
		target:       "withdraw target",
		docIDs:       []int64{doc},
		documentID:   doc,
		freshVerdict: types.TagVerdicts.Variant,
		freshModel:   "test",
	}, map[string]struct{}{})
	testutil.AssertNoError(t, err, "apply keep flip")
	if skipped {
		t.Fatal("a withdrawn alias must not report the flip as skipped")
	}
	testutil.AssertEqual(t, repointed, 1, "the document returns to the recreated name")

	if _, err := client.Queries.GetTagAliasByName(ctx, "withdraw query"); err == nil {
		t.Error("the alias row must be withdrawn before the name is recreated")
	}
	queryTag, err := client.Queries.GetTagByName(ctx, "withdraw query")
	testutil.AssertNoError(t, err, "the query name must be recreated")
	queryDocs, err := client.Queries.GetTagDocumentIDs(ctx, queryTag.ID)
	testutil.AssertNoError(t, err, "recreated tag assignments")
	testutil.AssertEqual(t, len(queryDocs), 1, "the document carries the recreated name")

	t.Run("an alias onto another canonical is left alone", func(t *testing.T) {
		otherID := database.MustCreateTag(t, client.Queries, "settle canonical")
		if _, err := client.Queries.InsertTagAlias(ctx, database.InsertTagAliasParams{
			AliasName:      "settle query",
			CanonicalTagID: otherID,
			RuleSetVersion: tags.IdentityRuleSetVersion,
		}); err != nil {
			t.Fatalf("seed an alias onto another canonical: %v", err)
		}
		doc2 := database.CreateUniqueDocument(t, client.Queries, "settle-doc")
		database.MustAddDocumentTag(t, client.Queries, doc2, targetID)

		repointed, skipped, err := r.applyKeepFlip(ctx, &entry{
			query:        "settle query",
			target:       "withdraw target",
			docIDs:       []int64{doc2},
			documentID:   doc2,
			freshVerdict: types.TagVerdicts.Variant,
			freshModel:   "test",
		}, map[string]struct{}{})
		testutil.AssertNoError(t, err, "the flip settles through the existing alias")
		if skipped {
			t.Fatal("settling through an alias must not report the flip as skipped")
		}
		testutil.AssertEqual(t, repointed, 0, "no documents move")
		if _, err := client.Queries.GetTagAliasByName(ctx, "settle query"); err != nil {
			t.Errorf("an alias onto another canonical must be left alone: %v", err)
		}
		if _, err := client.Queries.GetTagByName(ctx, "settle query"); err == nil {
			t.Error("the name must not be re-created while it resolves through its alias")
		}
	})
}

func latestVerdictsForPair(ctx context.Context, t *testing.T, client *database.Client, query, target string) []database.LatestTagVerdictsForPairsRow {
	t.Helper()
	rows, err := client.Queries.LatestTagVerdictsForPairs(ctx, database.LatestTagVerdictsForPairsParams{
		PolicyVersion: policy.Version,
		Queries:       []string{query},
		Targets:       []string{target},
	})
	testutil.AssertNoError(t, err, "latest verdicts for pair")
	return rows
}

func TestVerdictModelLabel(t *testing.T) {
	tests := []struct {
		name  string
		model sql.NullString
		want  string
	}{
		{"valid model", sql.NullString{String: "gpt-4o", Valid: true}, "gpt-4o"},
		{"empty string", sql.NullString{String: "", Valid: true}, "cached"},
		{"null", sql.NullString{}, "cached"},
		{"null with string", sql.NullString{String: "something", Valid: false}, "cached"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := verdictModelLabel(tt.model); got != tt.want {
				t.Errorf("verdictModelLabel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProvisionalCountsJSON(t *testing.T) {
	pc := ProvisionalCounts{
		Worklist:   10,
		ZeroAssign: 2,
		Promoted:   3,
		Rejudged:   4,
		Deferred:   1,
		NoJudge:    5,
		Skipped:    2,
		Failed:     1,
	}
	raw, err := json.Marshal(pc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]int
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	testutil.AssertEqual(t, m["worklist"], 10, "worklist")
	testutil.AssertEqual(t, m["zero_assignment"], 2, "zero_assignment")
	testutil.AssertEqual(t, m["promoted"], 3, "promoted")
	testutil.AssertEqual(t, m["rejudged"], 4, "rejudged")
	testutil.AssertEqual(t, m["deferred"], 1, "deferred")
	testutil.AssertEqual(t, m["no_judge"], 5, "no_judge")
	testutil.AssertEqual(t, m["skipped"], 2, "skipped")
	testutil.AssertEqual(t, m["failed"], 1, "failed")
}

func TestProvisionalCountsZero(t *testing.T) {
	pc := ProvisionalCounts{}
	raw, err := json.Marshal(pc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]int
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// Zero values should still be present in JSON (struct, not omitempty)
	for _, key := range []string{"worklist", "zero_assignment", "promoted", "rejudged", "deferred", "no_judge", "skipped", "failed"} {
		if _, ok := m[key]; !ok {
			t.Errorf("key %q missing from zero-value JSON", key)
		}
	}
}

func TestReportProvisionalPresent(t *testing.T) {
	report := Report{
		Worklist: WorklistCounts{Stale: 1},
		Skips:    map[string]int{},
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// ProvisionslCounts is a struct; Go's omitempty does not omit zero-valued structs,
	// so the key is always present. Verify the shape is correct.
	prov, ok := m["provisional"].(map[string]any)
	if !ok {
		t.Fatalf("provisional key missing or wrong type: %v", m["provisional"])
	}
	testutil.AssertEqual(t, int(prov["worklist"].(float64)), 0, "zero worklist")
}

func TestProvisionalOutcome(t *testing.T) {
	r := &Reconciler{logger: testutil.NewTestLogger()}

	cases := []struct {
		name         string
		decision     tags.AdmissionDecision
		docs         int64
		wantPromote  bool
		wantDeferred bool
	}{
		{
			name:         "admitted at the floor promotes",
			decision:     tags.AdmissionDecision{Outcome: tags.AdmissionAdmit, Reason: tags.ReasonAdmitted},
			docs:         10,
			wantPromote:  true,
			wantDeferred: false,
		},
		{
			name:         "admitted below the floor stays a silent pending candidate",
			decision:     tags.AdmissionDecision{Outcome: tags.AdmissionAdmit, Reason: tags.ReasonAdmitted},
			docs:         9,
			wantPromote:  false,
			wantDeferred: false,
		},
		{
			name:         "deferred at any mass stays for review",
			decision:     tags.AdmissionDecision{Outcome: tags.AdmissionDefer, Reason: tags.ReasonSingleSignal},
			docs:         5,
			wantPromote:  false,
			wantDeferred: true,
		},
		{
			name:         "rejected at any mass stays for review",
			decision:     tags.AdmissionDecision{Outcome: tags.AdmissionReject, Reason: tags.ReasonCorroborated},
			docs:         5,
			wantPromote:  false,
			wantDeferred: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			promote, deferred := r.provisionalOutcome("provisional tag", tc.decision, tc.docs, 10)
			testutil.AssertEqual(t, promote, tc.wantPromote, "promote")
			testutil.AssertEqual(t, deferred, tc.wantDeferred, "deferred")
		})
	}
}

// TestSweepProvisionalTags_CompositionHold pins the sweep's half of D24: a held compound past the
// grace cutoff is counted as skipped before the verdict lookup, so it neither promotes nor enters
// the re-judge budget — which this run could not serve anyway without a configured quality judge.
func TestSweepProvisionalTags_CompositionHold(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	tagID := database.MustCreateTag(t, client.Queries, "held sweep compound")
	if _, err := client.DB().ExecContext(ctx,
		`UPDATE tag SET promoted_at = NULL, created_at = now() - interval '90 days' WHERE id = $1`, tagID); err != nil {
		t.Fatalf("backdate provisional tag: %v", err)
	}
	docID := database.CreateUniqueDocument(t, client.Queries, "held sweep compound")
	database.MustAddDocumentTag(t, client.Queries, docID, tagID)
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_composition_event
		    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
		VALUES ($1, $2, '[]'::jsonb, 'keep', $3, $4, now())`,
		docID, "held sweep compound", tags.CompositionReasonSplitDefer, analyzer.TagSplitVersion); err != nil {
		t.Fatalf("seed composition event: %v", err)
	}

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 1, "worklist")
	testutil.AssertEqual(t, report.Provisional.Skipped, 1, "held skip")
	testutil.AssertEqual(t, report.Provisional.Promoted, 0, "no promotion")

	var isPromoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", tagID).Scan(&isPromoted),
		"read promoted state")
	testutil.AssertEqual(t, isPromoted, false, "the held compound stays provisional")
}

// TestSweepProvisionalTags_Acceptance pins the sweep's half of the operator acceptance: an accepted
// defer follows the ordinary floor rule — at the floor it promotes, below it stays a silent pending
// candidate — while an unaccepted deferral at the same mass still stays for review, so the acceptance
// alone is what admits the value to the promotion paths.
func TestSweepProvisionalTags_Acceptance(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const deferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`
	seed := func(t *testing.T, name string, docs int, accepted bool) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			`UPDATE tag SET promoted_at = NULL, created_at = now() - interval '90 days' WHERE id = $1`, id); err != nil {
			t.Fatalf("backdate provisional tag: %v", err)
		}
		verdictDoc := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
		for i := 1; i < docs; i++ {
			database.MustAddDocumentTag(t, client.Queries,
				database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("%s doc %d", name, i)), id)
		}
		database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, name, deferCriteria,
			"defer", analyzer.TagQualityVersion)
		// the acceptance must postdate the fresh verdict, so age the verdict
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag_quality_event SET verdict_at = now() - interval '1 hour' WHERE tag_name = $1", name); err != nil {
			t.Fatalf("age verdict: %v", err)
		}
		if accepted {
			if _, err := client.DB().ExecContext(ctx,
				"UPDATE tag SET accepted_at = now() WHERE id = $1", id); err != nil {
				t.Fatalf("stamp acceptance: %v", err)
			}
		}
		return id
	}

	atFloor := seed(t, "accept sweep at floor", 10, true)
	belowFloor := seed(t, "accept sweep below floor", 1, true)
	unaccepted := seed(t, "accept sweep unaccepted", 10, false)

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 3, "worklist")
	testutil.AssertEqual(t, report.Provisional.Skipped, 0, "no hold to skip")
	testutil.AssertEqual(t, report.Provisional.Promoted, 1, "only the accepted value at the floor promotes")

	assertPromoted := func(label string, id int64, want bool) {
		t.Helper()
		var got bool
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&got),
			"read promoted state")
		testutil.AssertEqual(t, got, want, label)
	}
	assertPromoted("accepted at the floor", atFloor, true)
	assertPromoted("accepted below the floor", belowFloor, false)
	assertPromoted("unaccepted at the floor", unaccepted, false)
}

// TestSweepProvisionalTags_RepromotesDemotedAtFloor pins the re-promotion contract: a demoted value whose
// live mass returns to the floor re-promotes through its stored admit verdict no matter how young the row
// is, the demotion stamps clear, and the report counts it as a re-promotion; below the floor the demotion
// stands.
func TestSweepProvisionalTags_RepromotesDemotedAtFloor(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const admitCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true}`
	seed := func(t *testing.T, name string, docs int) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET created_at = now() - interval '1 day',
			demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1`, id); err != nil {
			t.Fatalf("stamp the demotion: %v", err)
		}
		verdictDoc := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
		for i := 1; i < docs; i++ {
			database.MustAddDocumentTag(t, client.Queries,
				database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("%s doc %d", name, i)), id)
		}
		database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, name, admitCriteria,
			"admit", analyzer.TagQualityVersion)
		return id
	}

	atFloor := seed(t, "repromote demote at floor", 10)
	belowFloor := seed(t, "repromote demote below floor", 1)

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 2, "both demoted rows skip the age gate")
	testutil.AssertEqual(t, report.Provisional.Promoted, 1, "only the row at the floor re-promotes")
	testutil.AssertEqual(t, report.Provisional.Repromoted, 1, "the promotion is counted as a re-promotion")
	testutil.AssertEqual(t, report.Provisional.Rejudged, 0, "the stored admit verdict decides without a judge")

	var promoted, demoted bool
	var reason, standing string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, ''), standing_source
			 FROM tag WHERE id = $1`, atFloor).Scan(&promoted, &demoted, &reason, &standing),
		"read the at-floor row")
	if !promoted || demoted || reason != "" {
		t.Errorf("the floor-recovered value re-promotes with its stamps cleared: promoted=%t demoted=%t reason=%q",
			promoted, demoted, reason)
	}
	testutil.AssertEqual(t, standing, tags.StandingAuto, "an automatic re-promotion stays re-judgeable")

	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, belowFloor).Scan(&promoted, &demoted, &reason),
		"read the below-floor row")
	if promoted || !demoted || reason != tags.DemotionMassDecay {
		t.Errorf("the sub-floor demotion stands: promoted=%t demoted=%t reason=%q", promoted, demoted, reason)
	}
}

// TestSweepProvisionalTags_OperatorDemotionNeverRepromotes pins the operator-precedence rule on the
// re-promotion path: a demotion an editor granted is never undone by the sweep, whatever the row's age,
// verdict, or mass.
func TestSweepProvisionalTags_OperatorDemotionNeverRepromotes(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const admitCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":true}`
	seed := func(t *testing.T, name, age string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			fmt.Sprintf(`UPDATE tag SET created_at = now() - interval '%s',
				demoted_at = now(), demoted_reason = 'operator' WHERE id = $1`, age), id); err != nil {
			t.Fatalf("stamp the demotion: %v", err)
		}
		verdictDoc := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
		for i := 1; i < 10; i++ {
			database.MustAddDocumentTag(t, client.Queries,
				database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("%s doc %d", name, i)), id)
		}
		database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, name, admitCriteria,
			"admit", analyzer.TagQualityVersion)
		return id
	}

	young := seed(t, "operator demote young", "1 day")
	old := seed(t, "operator demote old", "90 days")

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 0, "operator demotions never reach the worklist")
	testutil.AssertEqual(t, report.Provisional.Promoted, 0, "the editor's demotion is not undone")
	testutil.AssertEqual(t, report.Provisional.Repromoted, 0, "no re-promotion is counted")

	for _, id := range []int64{young, old} {
		var promoted, demoted bool
		var reason string
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
				 FROM tag WHERE id = $1`, id).Scan(&promoted, &demoted, &reason),
			"read the operator-demoted row")
		if promoted || !demoted || reason != tags.DemotionOperator {
			t.Errorf("the operator demotion stands untouched: promoted=%t demoted=%t reason=%q",
				promoted, demoted, reason)
		}
	}
}

// TestSweepProvisionalTags_AcceptedDemotionRepromotes pins the accepted path: an acceptance survives a
// demotion, and once the mass returns to the floor the deferred value promotes with the operator standing
// its waiver grants, without waiting out the newborn grace.
func TestSweepProvisionalTags_AcceptedDemotionRepromotes(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const deferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`
	id := database.MustCreateTag(t, client.Queries, "accepted demote re-promote")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET created_at = now() - interval '1 day',
		demoted_at = now(), demoted_reason = 'mass_decay', accepted_at = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("stamp the demotion and acceptance: %v", err)
	}
	verdictDoc := database.CreateUniqueDocument(t, client.Queries, "accepted demote re-promote")
	database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
	for i := 1; i < 10; i++ {
		database.MustAddDocumentTag(t, client.Queries,
			database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("accepted demote doc %d", i)), id)
	}
	database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, "accepted demote re-promote",
		deferCriteria, "defer", analyzer.TagQualityVersion)

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 1, "the demoted row skips the age gate")
	testutil.AssertEqual(t, report.Provisional.Promoted, 1, "the acceptance waives the deferral at the floor")
	testutil.AssertEqual(t, report.Provisional.Repromoted, 1, "the promotion is counted as a re-promotion")
	testutil.AssertEqual(t, report.Provisional.Rejudged, 0, "the stored defer decides without a judge")

	var promoted, demoted bool
	var standing string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, standing_source
			 FROM tag WHERE id = $1`, id).Scan(&promoted, &demoted, &standing),
		"read the row")
	if !promoted || demoted {
		t.Error("the accepted value re-promotes with its stamps cleared")
	}
	testutil.AssertEqual(t, standing, tags.StandingOperator, "the acceptance grants operator standing")
}

// TestSweepProvisionalTags_DemotedDeferStaysForReview pins the deferred path's boundary: the recurrence
// floor alone never re-promotes a demoted deferral — that re-examination belongs to a later change.
func TestSweepProvisionalTags_DemotedDeferStaysForReview(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const deferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`
	id := database.MustCreateTag(t, client.Queries, "demoted defer re-promote")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET created_at = now() - interval '1 day',
		demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1`, id); err != nil {
		t.Fatalf("stamp the demotion: %v", err)
	}
	verdictDoc := database.CreateUniqueDocument(t, client.Queries, "demoted defer re-promote")
	database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
	for i := 1; i < 10; i++ {
		database.MustAddDocumentTag(t, client.Queries,
			database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("demoted defer doc %d", i)), id)
	}
	database.MustInsertTagQualityEvent(t, client.Queries, verdictDoc, "demoted defer re-promote",
		deferCriteria, "defer", analyzer.TagQualityVersion)

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 1, "the demoted row skips the age gate")
	testutil.AssertEqual(t, report.Provisional.Promoted, 0, "the floor alone never promotes a deferral")
	testutil.AssertEqual(t, report.Provisional.Repromoted, 0, "no re-promotion is counted")
	testutil.AssertEqual(t, report.Provisional.Rejudged, 0, "a stored verdict is never re-judged")

	var promoted, demoted bool
	var reason string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, id).Scan(&promoted, &demoted, &reason),
		"read the row")
	if promoted || !demoted || reason != tags.DemotionMassDecay {
		t.Errorf("the demotion stands for review: promoted=%t demoted=%t reason=%q", promoted, demoted, reason)
	}
}

// TestSweepProvisionalTags_VerdictlessDemotionRepromotesThroughRejudge pins the judge path: a demoted row
// with no verdict is re-judged like any provisional candidate, and a fresh admit at the floor re-promotes
// it under the re-promotion audit reason.
func TestSweepProvisionalTags_VerdictlessDemotionRepromotesThroughRejudge(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	id := database.MustCreateTag(t, client.Queries, "verdictless demote re-promote")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET created_at = now() - interval '1 day',
		demoted_at = now(), demoted_reason = 'mass_decay' WHERE id = $1`, id); err != nil {
		t.Fatalf("stamp the demotion: %v", err)
	}
	for i := range 10 {
		database.MustAddDocumentTag(t, client.Queries,
			database.CreateUniqueDocument(t, client.Queries, fmt.Sprintf("verdictless demote doc %d", i)), id)
	}

	judge := &fakeQualityJudge{quality: []analyzer.TagQualityResult{{
		Index: 0, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassNotPerson,
		Atomic: true, NotFormGenre: true,
	}}}
	r := newQualityJudgeReconciler(t, client, judge)
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagQuality:   config.TagQualityConfig{Enabled: true},
		TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10, MaxRejudge: 10},
	}}
	report := &Report{}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 1, "the demoted row skips the age gate")
	testutil.AssertEqual(t, report.Provisional.Rejudged, 1, "the missing verdict is judged fresh")
	testutil.AssertEqual(t, report.Provisional.Promoted, 1, "the fresh admit re-promotes at the floor")
	testutil.AssertEqual(t, report.Provisional.Repromoted, 1, "the promotion is counted as a re-promotion")

	var promoted, demoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL FROM tag WHERE id = $1", id).
			Scan(&promoted, &demoted),
		"read the row")
	if !promoted || demoted {
		t.Error("the judged value re-promotes with its stamps cleared")
	}
}

func TestBuildCompoundWorklist_DecidedDropQueuesDemotion(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}

	database.MustCreateTag(t, client.Queries, "drop standing")
	provisionalID := database.MustCreateTag(t, client.Queries, "drop pending")
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now() WHERE name = 'drop standing'"); err != nil {
		t.Fatalf("set standing: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = NULL WHERE id = $1", provisionalID); err != nil {
		t.Fatalf("set provisional: %v", err)
	}
	// one decided no-dimension drop over both compounds, under the current criteria version
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_composition_event
		    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
		VALUES (NULL, $1, '[]'::jsonb, 'drop', $2, $3, now()),
		       (NULL, $4, '[]'::jsonb, 'drop', $2, $3, now())`,
		tags.StoredName("drop standing"), tags.CompositionReasonNoDimension, analyzer.TagSplitVersion,
		tags.StoredName("drop pending")); err != nil {
		t.Fatalf("seed decided drops: %v", err)
	}
	allTags, err := client.Queries.ListAllTags(ctx)
	testutil.AssertNoError(t, err, "list tags")

	report := &Report{Skips: map[string]int{}}
	entries := r.buildCompoundWorklist(ctx, allTags, nil, report)

	if len(entries) != 1 {
		t.Fatalf("entries = %d, want only the decided drop that still stands", len(entries))
	}
	if entries[0].name != "drop standing" {
		t.Errorf("entries[0].name = %q, want the promoted drop standing", entries[0].name)
	}
	if !entries[0].demote {
		t.Error("a decided drop of a standing value queues a revocation")
	}
	testutil.AssertEqual(t, entries[0].reason, tags.CompositionReasonNoDimension, "the journal reason")
	testutil.AssertEqual(t, report.Skips["decided"], 1, "the provisional drop has no standing to revoke")
}

// TestBuildCompoundWorklist_DecidedKeepSkipsJudgment pins the released named-unit keep's path through
// the worklist: with the reason no longer a hold, a decided named_unit_reconstructible keep must land
// on the decided skip rather than the judgment queue — re-judging it every sweep would append rows for
// a keep that is already final.
// TestCompoundEntryFor_RedisposeKeep pins the sweep's re-disposition branch: a stored relational keep
// resting on the promoted-parts proxy re-enters the worklist as a re-dispose entry instead of the
// decided skip, while a substrate hold routes to review and a decided non-proxy keep stays decided.
func TestCompoundEntryFor_RedisposeKeep(t *testing.T) {
	proxy := func() map[string]tags.CompositionState {
		return map[string]tags.CompositionState{tags.StoredName("proxy maturity"): {
			Disposition:   tags.CompositionKeep,
			Decided:       true,
			Reason:        tags.CompositionReasonRelationalKeep,
			ReadingSource: tags.ReconstructibilitySourceProxy,
		}}
	}

	t.Run("a proxy relational keep re-enters as a re-dispose entry", func(t *testing.T) {
		entry, skip := compoundEntryFor("proxy maturity", true, "", 3, nil, nil, proxy())
		if skip != "" {
			t.Fatalf("skip = %q, want the candidate to enter the worklist", skip)
		}
		if entry == nil || !entry.redispose {
			t.Fatalf("entry = %+v, want a re-dispose entry", entry)
		}
		if entry.name != "proxy maturity" || entry.docCount != 3 {
			t.Errorf("entry = %+v, want the candidate name and standing mass", entry)
		}
	})

	t.Run("a substrate relational keep stays a composition hold", func(t *testing.T) {
		held := map[string]string{"proxy maturity": tags.CompositionReasonRelationalKeep}
		states := map[string]tags.CompositionState{tags.StoredName("proxy maturity"): {
			Disposition:   tags.CompositionKeep,
			Decided:       true,
			Reason:        tags.CompositionReasonRelationalKeep,
			ReadingSource: tags.ReconstructibilitySourceSubstrate,
		}}
		if entry, skip := compoundEntryFor("proxy maturity", true, "", 1, nil, held, states); entry != nil || skip != "composition_hold" {
			t.Errorf("got entry=%+v skip=%q, want the composition hold", entry, skip)
		}
	})

	t.Run("a decided non-proxy keep stays decided", func(t *testing.T) {
		states := map[string]tags.CompositionState{tags.StoredName("proxy maturity"): {
			Disposition: tags.CompositionKeep,
			Decided:     true,
			Reason:      tags.CompositionReasonNamedUnit,
		}}
		if entry, skip := compoundEntryFor("proxy maturity", false, "", 1, nil, nil, states); entry != nil || skip != "decided" {
			t.Errorf("got entry=%+v skip=%q, want the decided skip", entry, skip)
		}
	})

	t.Run("an undecided candidate owes a fresh judgment", func(t *testing.T) {
		entry, skip := compoundEntryFor("proxy maturity", false, "", 1, nil, nil,
			map[string]tags.CompositionState{})
		if entry == nil || entry.redispose {
			t.Errorf("entry = %+v, want a plain judgment entry", entry)
		}
		if skip != "" {
			t.Errorf("skip = %q, want none", skip)
		}
	})
}

// TestDecideCompoundSplits_RedisposeKeep pins the re-disposition loop without a judge: a re-dispose
// entry leaves the run with the store-maturity tally and no split — the deterministic conjunction
// path must never pick up a decided keep.
func TestDecideCompoundSplits_RedisposeKeep(t *testing.T) {
	cfg := &config.Config{}
	r := &Reconciler{logger: testutil.NewTestLogger()}
	entries := []*compoundEntry{{name: "proxy maturity", redispose: true}}

	r.decideCompoundSplits(context.Background(), cfg, entries, nil, nil)

	if entries[0].split {
		t.Error("a re-dispose entry must never split through the deterministic path")
	}
	if entries[0].skipReason != skipStoreMaturityPending {
		t.Errorf("skipReason = %q, want the store-maturity wait %q", entries[0].skipReason, skipStoreMaturityPending)
	}

	report := &Report{Skips: map[string]int{}}
	r.planCompoundSplits(entries, report)
	if report.Skips[skipStoreMaturityPending] != 1 {
		t.Errorf("skips = %v, want the store-maturity tally carried to the report", report.Skips)
	}
}

// TestDecideCompoundSplits_ProxyKeepWritesNothing pins the judged re-disposition: a compound whose fresh
// row still rests on the promoted-parts proxy tallies the store-maturity wait and leaves the journal
// untouched; a compound whose verdict changed journals the one changed row; and a degraded row is
// never journaled, so an outage cannot make the sweep's own hold filter skip the compound later.
func TestDecideCompoundSplits_ProxyKeepWritesNothing(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	countRows := func(t *testing.T, candidate string) int {
		t.Helper()
		var n int
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT count(*) FROM tag_composition_event WHERE candidate = $1",
				tags.StoredName(candidate)).Scan(&n),
			"count journal rows")
		return n
	}
	seedProxyKeep := func(t *testing.T, candidate string) {
		t.Helper()
		if _, err := client.DB().ExecContext(ctx, `
			INSERT INTO tag_composition_event
			    (document_id, candidate, parts, disposition, reason, reading, criteria_version, model, created_at)
			VALUES (NULL, $1, '["beacon","hill"]'::jsonb, 'keep', 'relational_keep',
			        '{"source":"proxy"}'::jsonb, $2, 'judge-m', now())`,
			tags.StoredName(candidate), analyzer.TagSplitVersion); err != nil {
			t.Fatalf("seed stored proxy keep: %v", err)
		}
	}
	runnerWith := func(t *testing.T, judge sweepStubGate) *tools.Runner {
		t.Helper()
		runner := &tools.Runner{}
		setUnexportedField(t, runner, "logger", log.NewDiscardLogger())
		setUnexportedField(t, runner, "config", &config.Config{
			Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0}},
		})
		setUnexportedField(t, runner, "tagLexicalGate", judge)
		return runner
	}
	decide := func(t *testing.T, names []string, judge sweepStubGate) []*compoundEntry {
		t.Helper()
		entries := make([]*compoundEntry, len(names))
		for i, name := range names {
			entries[i] = &compoundEntry{name: name}
		}
		r := &Reconciler{client: client, runner: runnerWith(t, judge), logger: logger,
			tag: curation.NewTag(client, logger, testutil.NewMockEmbedder())}
		r.decideCompoundSplits(ctx,
			&config.Config{Enricher: config.EnricherConfig{
				TagAdjudicator: config.TagAdjudicatorConfig{Enabled: true},
			}},
			entries, nil, nil)
		return entries
	}

	t.Run("an unchanged proxy keep tallies the wait and writes nothing", func(t *testing.T) {
		seedProxyKeep(t, "beacon hill")
		seedPartVerdicts(t, client.Queries, []string{"beacon", "hill", "beacon hill"}, true)
		seedCompoundVerdict(t, client.Queries, "beacon hill", analyzer.TagCompoundNamedUnit)
		journaled := decide(t, []string{"beacon hill"}, sweepStubGate{})
		if journaled[0].skipReason != skipStoreMaturityPending {
			t.Errorf("skipReason = %q, want the store-maturity wait", journaled[0].skipReason)
		}
		if journaled[0].split || journaled[0].demote || journaled[0].notify {
			t.Errorf("entry = %+v, want no split, demotion, or notification", journaled[0])
		}
		testutil.AssertEqual(t, countRows(t, "beacon hill"), 1, "an unchanged keep writes no journal row")
	})

	t.Run("a changed verdict journals the one changed row", func(t *testing.T) {
		seedPartVerdicts(t, client.Queries, []string{"granite", "slab", "granite slab"}, false)
		seedCompoundVerdict(t, client.Queries, "granite slab", analyzer.TagCompoundNamedUnit)
		journaled := decide(t, []string{"granite slab"}, sweepStubGate{})
		if journaled[0].skipReason != tags.CompositionReasonNamedUnit {
			t.Errorf("skipReason = %q, want the fresh keep reason", journaled[0].skipReason)
		}
		testutil.AssertEqual(t, countRows(t, "granite slab"), 1, "a changed verdict journals one row")
	})

	t.Run("a degraded row is never journaled", func(t *testing.T) {
		journaled := decide(t, []string{"silent orbit"}, sweepStubGate{})
		if journaled[0].skipReason != tags.CompositionReasonJudgeUnavailable {
			t.Errorf("skipReason = %q, want the degraded keep standing aside", journaled[0].skipReason)
		}
		testutil.AssertEqual(t, countRows(t, "silent orbit"), 0, "a degraded verdict journals nothing")
	})
}

// sweepStubGate answers every judged split pass the sweep reaches, so a re-disposition test runs the
// cache-free paths without an LLM: nonempty replies judge, empty replies degrade.
type sweepStubGate struct {
	analyzer.TagAdjudicator
	analyzer.TagLexicalGate
	parts     []analyzer.TagPartResult
	compounds []analyzer.TagCompoundResult
}

func (s sweepStubGate) JudgeTagParts(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	if len(s.parts) == 0 {
		return nil, nil
	}
	if len(s.parts) != len(values) {
		return nil, nil
	}
	return s.parts, nil
}

func (s sweepStubGate) JudgeTagCompounds(_ context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
	if len(s.compounds) == 0 {
		return nil, nil
	}
	if len(s.compounds) != len(candidates) {
		return nil, nil
	}
	return s.compounds, nil
}

func TestBuildCompoundWorklist_DecidedKeepSkipsJudgment(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}

	database.MustCreateTag(t, client.Queries, "cold war")
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_composition_event
		    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
		VALUES (NULL, $1, '[]'::jsonb, 'keep', $2, $3, now())`,
		tags.StoredName("cold war"), tags.CompositionReasonNamedUnitReconstructible,
		analyzer.TagSplitVersion); err != nil {
		t.Fatalf("seed decided keep: %v", err)
	}
	allTags, err := client.Queries.ListAllTags(ctx)
	testutil.AssertNoError(t, err, "list tags")

	report := &Report{Skips: map[string]int{}}
	entries := r.buildCompoundWorklist(ctx, allTags, nil, report)

	if len(entries) != 0 {
		t.Fatalf("entries = %v, want none: a decided keep owes no judgment", entries)
	}
	testutil.AssertEqual(t, report.Skips["decided"], 1, "the released reason lands on the decided skip")
}

func TestSweepPromotedTags_MassDecayDemotesAndSparesSeeded(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	// a promoted value with no live documents has decayed below the recurrence floor
	decayed := database.MustCreateTag(t, client.Queries, "decayed standpoints")
	// the seed inventory is operator-owned and never reaches the demotion arm
	seeded := database.MustCreateTag(t, client.Queries, "seeded standpoints")
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now(), created_at = now() - interval '1 day' WHERE id = $1", decayed); err != nil {
		t.Fatalf("set standing: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now(), seeded = true WHERE id = $1", seeded); err != nil {
		t.Fatalf("mark seeded: %v", err)
	}

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{MaxRejudge: 10, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepPromotedTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Demotion.Worklist, 1, "the seeded value never reaches the worklist")
	testutil.AssertEqual(t, report.Demotion.MassDecay, 1, "mass decay trigger")
	testutil.AssertEqual(t, report.Demotion.Demoted, 1, "the influence is revoked")

	var promoted, demoted bool
	var reason string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, decayed).Scan(&promoted, &demoted, &reason),
		"read the decayed row")
	if promoted {
		t.Error("the decayed value loses its standing")
	}
	if !demoted {
		t.Error("the revocation is recorded on the row")
	}
	testutil.AssertEqual(t, reason, tags.DemotionMassDecay, "the row names the trigger")

	var seededPromoted, seededDemoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL FROM tag WHERE id = $1",
			seeded).Scan(&seededPromoted, &seededDemoted),
		"read the seeded row")
	if !seededPromoted || seededDemoted {
		t.Error("the operator-owned value keeps its standing untouched")
	}
}

func TestSweepPromotedTags_RunBoundIsSharedWithRejudge(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	// two decayed values and one whose mass still stands, under a one-unit bound
	database.MustCreateTag(t, client.Queries, "decay standpoints one")
	database.MustCreateTag(t, client.Queries, "decay standpoints two")
	standing := database.MustCreateTag(t, client.Queries, "standing standpoints")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET promoted_at = now(),
		created_at = now() - interval '1 day'
		WHERE name IN ('decay standpoints one', 'decay standpoints two', 'standing standpoints')`); err != nil {
		t.Fatalf("set standing: %v", err)
	}
	for range 10 {
		docID := database.CreateUniqueDocument(t, client.Queries, "standing standpoints")
		database.MustAddDocumentTag(t, client.Queries, docID, standing)
	}

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{MaxRejudge: 1, RecurrenceFloor: 10},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{}
	r.sweepPromotedTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Demotion.MassDecay, 1, "the bound admits one revocation")
	testutil.AssertEqual(t, report.Demotion.Demoted, 1, "one revocation applied")
	testutil.AssertEqual(t, report.Capped, 2, "one revocation and one re-judge both wait for the next run")
	testutil.AssertEqual(t, report.Demotion.Rejudged, 0, "no re-judge capacity remains this run")

	var decayedCount int
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM tag
			 WHERE name IN ('decay standpoints one', 'decay standpoints two') AND demoted_at IS NOT NULL`).Scan(&decayedCount),
		"count demoted decayed rows")
	testutil.AssertEqual(t, decayedCount, 1, "exactly one decayed value demoted")
	var stillPromoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", standing).Scan(&stillPromoted),
		"read the standing row")
	testutil.AssertEqual(t, stillPromoted, true, "the value above the floor keeps its influence")
}

// TestSweepPromotedTags_MassDecayGraceAndFloor pins the two configurable knobs of the mass-decay demotion:
// a tag younger than the demotion grace keeps its standing, a tag past it decays, and a tag at or above
// a non-default recurrence floor is never revoked — a baked-in floor of 10 would demote it here.
func TestSweepPromotedTags_MassDecayGraceAndFloor(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	young := database.MustCreateTag(t, client.Queries, "young decayed standpoints")
	old := database.MustCreateTag(t, client.Queries, "old decayed standpoints")
	above := database.MustCreateTag(t, client.Queries, "old standing standpoints")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET promoted_at = now(),
		created_at = now() - interval '5 days' WHERE id IN ($1, $2)`, old, above); err != nil {
		t.Fatalf("set standing: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now() WHERE id = $1", young); err != nil {
		t.Fatalf("set standing: %v", err)
	}
	for range 4 {
		database.MustAddDocumentTag(t, client.Queries,
			database.CreateUniqueDocument(t, client.Queries, "standing standpoints"), above)
	}

	cfg := &config.Config{
		Enricher: config.EnricherConfig{
			TagReconcile: config.TagReconcileConfig{MaxRejudge: 10, RecurrenceFloor: 3, DemotionGraceDays: 3},
		},
	}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		runner: &tools.Runner{},
		logger: logger,
	}
	report := &Report{Skips: map[string]int{}}
	r.sweepPromotedTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Skips["demotion_grace"], 1, "the young tag is spared by the grace")
	testutil.AssertEqual(t, report.Demotion.MassDecay, 1, "only the past-grace tag decays")
	testutil.AssertEqual(t, report.Demotion.Demoted, 1, "the revocation applied")
	testutil.AssertEqual(t, report.Demotion.NoJudge, 1, "the above-floor tag has no verdict and no judge")

	var promoted, demoted bool
	var reason string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, young).Scan(&promoted, &demoted, &reason),
		"read the young row")
	if !promoted || demoted {
		t.Error("a tag inside the grace window keeps its standing")
	}
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, old).Scan(&promoted, &demoted, &reason),
		"read the old row")
	if promoted || !demoted {
		t.Error("a tag past the grace window loses its standing")
	}
	testutil.AssertEqual(t, reason, tags.DemotionMassDecay, "the row names the trigger")
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", above).Scan(&promoted),
		"read the above-floor row")
	testutil.AssertEqual(t, promoted, true, "four live documents clear a floor of three")
}

// fakeQualityJudge answers the rubric and the parts pass so the re-judge paths run without an LLM.
type fakeQualityJudge struct {
	analyzer.TagAdjudicator
	analyzer.TagLexicalGate
	analyzer.TagQualityJudge
	quality []analyzer.TagQualityResult
}

func (f *fakeQualityJudge) JudgeTagQuality(_ context.Context, _ string, _ []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
	return f.quality, nil
}

func (f *fakeQualityJudge) JudgeTagParts(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	results := make([]analyzer.TagPartResult, len(values))
	for i := range values {
		results[i] = analyzer.TagPartResult{Index: i, Dimensional: true}
	}
	return results, nil
}

// newQualityJudgeReconciler wires a reconciler whose runner answers through judge.
func newQualityJudgeReconciler(t *testing.T, client *database.Client, judge *fakeQualityJudge) *Reconciler {
	t.Helper()
	logger := testutil.NewTestLogger()
	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", log.NewDiscardLogger())
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{}},
	})
	setUnexportedField(t, runner, "tagQualityJudge", judge)
	setUnexportedField(t, runner, "tagAdjudicator", judge)
	setUnexportedField(t, runner, "tagLexicalGate", judge)
	return &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		runner: runner,
		logger: logger,
	}
}

// TestSweepPromotedTags_OperatorStandingNotifiesWithoutDemoting pins the invariant: a criteria-version
// re-judge that disagrees with an operator-promoted value keeps its standing and reports the reason, while
// the same fresh verdict demotes an automatically promoted value.
func TestSweepPromotedTags_OperatorStandingNotifiesWithoutDemoting(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	pinned := database.MustCreateTag(t, client.Queries, "pinned sweep value")
	auto := database.MustCreateTag(t, client.Queries, "auto sweep value")
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now(), standing_source = 'operator' WHERE id = $1", pinned); err != nil {
		t.Fatalf("set pinned standing: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = now() WHERE id = $1", auto); err != nil {
		t.Fatalf("set auto standing: %v", err)
	}
	database.MustAddDocumentTag(t, client.Queries,
		database.CreateUniqueDocument(t, client.Queries, "pinned sweep document"), pinned)
	database.MustAddDocumentTag(t, client.Queries,
		database.CreateUniqueDocument(t, client.Queries, "auto sweep document"), auto)

	judge := &fakeQualityJudge{quality: []analyzer.TagQualityResult{{
		Index: 0, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassNotPerson,
		Atomic: true, NotFormGenre: true, Defer: true,
	}}}
	r := newQualityJudgeReconciler(t, client, judge)
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagQuality:   config.TagQualityConfig{Enabled: true},
		TagReconcile: config.TagReconcileConfig{MaxRejudge: 10, RecurrenceFloor: 0},
	}}
	report := &Report{Skips: map[string]int{}}
	r.sweepPromotedTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Demotion.Rejudged, 2, "both values are re-judged")
	testutil.AssertEqual(t, report.Demotion.Notified, 1, "only the operator-standing value is kept")
	testutil.AssertEqual(t, report.Demotion.Demoted, 1, "the automatic value loses its influence")
	if len(report.Notified) != 1 || report.Notified[0].Name != "pinned sweep value" ||
		report.Notified[0].Reason != tags.ReasonJudgeDefer {
		t.Fatalf("notified = %+v, want the pinned value named with the fresh verdict", report.Notified)
	}

	var promoted, demoted bool
	var reason string
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, pinned).Scan(&promoted, &demoted, &reason),
		"read the pinned row")
	if !promoted || demoted {
		t.Error("operator standing survives the criteria disagreement")
	}
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			`SELECT promoted_at IS NOT NULL, demoted_at IS NOT NULL, coalesce(demoted_reason, '')
			 FROM tag WHERE id = $1`, auto).Scan(&promoted, &demoted, &reason),
		"read the automatic row")
	if promoted || !demoted {
		t.Error("the automatic value answers to the demotion rules")
	}
	testutil.AssertEqual(t, reason, tags.ReasonJudgeDefer, "the row names the fresh trigger")
}

// TestSweepProvisionalTags_AcceptanceSurvivesFreshReject pins the durable waiver: a fresh rejection of an
// accepted value keeps the acceptance, leaves the value for review, and reports the disagreement.
func TestSweepProvisionalTags_AcceptanceSurvivesFreshReject(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	id := database.MustCreateTag(t, client.Queries, "accepted reject value")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET promoted_at = NULL,
		created_at = now() - interval '90 days', accepted_at = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("seed the accepted provisional value: %v", err)
	}
	database.MustAddDocumentTag(t, client.Queries,
		database.CreateUniqueDocument(t, client.Queries, "accepted reject document"), id)

	judge := &fakeQualityJudge{quality: []analyzer.TagQualityResult{{
		Index: 0, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassRealIndividual,
		Atomic: true, NotFormGenre: true,
	}}}
	r := newQualityJudgeReconciler(t, client, judge)
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagQuality:   config.TagQualityConfig{Enabled: true},
		TagReconcile: config.TagReconcileConfig{ProvisionalGraceDays: 30, RecurrenceFloor: 10, MaxRejudge: 10},
	}}
	report := &Report{Skips: map[string]int{}}
	r.sweepProvisionalTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Provisional.Worklist, 1, "worklist")
	testutil.AssertEqual(t, report.Provisional.Rejudged, 1, "the fresh verdict ran")
	testutil.AssertEqual(t, report.Provisional.Notified, 1, "the accepted value reports the disagreement")
	testutil.AssertEqual(t, report.Provisional.Deferred, 0, "an accepted value is not merely deferred")
	testutil.AssertEqual(t, report.Provisional.Promoted, 0, "a rejection never promotes")

	var promoted, accepted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL, accepted_at IS NOT NULL FROM tag WHERE id = $1", id).
			Scan(&promoted, &accepted),
		"read the row")
	if promoted {
		t.Error("the rejected value stays provisional")
	}
	if !accepted {
		t.Error("the fresh rejection must not revert the operator acceptance")
	}
}

// TestRejudge_QualityScope_HeldTagStaysProvisional pins the hold gate: an admitting re-judge still leaves
// an identity-held value for review instead of promoting it.
func TestRejudge_QualityScope_HeldTagStaysProvisional(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	id := database.MustCreateTag(t, client.Queries, "held rejudge value")
	database.MustCreateTag(t, client.Queries, "held rejudge anchor")
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE tag SET promoted_at = NULL, created_at = now() - interval '1 day' WHERE id = $1", id); err != nil {
		t.Fatalf("make provisional: %v", err)
	}
	database.MustAddDocumentTag(t, client.Queries,
		database.CreateUniqueDocument(t, client.Queries, "held rejudge document"), id)
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_identity_event (kind, candidate, criteria, verdict, model, rule_set_version)
		VALUES ('fold_gate', $1, '{"proposed_fold":"held rejudge anchor"}'::jsonb, 'rejected', 'judge', $2)`,
		"held rejudge value", tags.IdentityRuleSetVersion); err != nil {
		t.Fatalf("seed the identity hold: %v", err)
	}

	judge := &fakeQualityJudge{quality: []analyzer.TagQualityResult{{
		Index: 0, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassNotPerson,
		Atomic: true, NotFormGenre: true,
	}}}
	r := newQualityJudgeReconciler(t, client, judge)
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagQuality:   config.TagQualityConfig{Enabled: true},
		TagReconcile: config.TagReconcileConfig{RecurrenceFloor: 1},
	}}
	r.getConfig = func() *config.Config { return cfg }

	report, err := r.Rejudge(ctx, RejudgeRequest{TagID: id, Scope: string(tags.RejudgeScopeQuality)})
	testutil.AssertNoError(t, err, "rejudge")
	if report.Promoted {
		t.Error("a held value must not promote on an admitting verdict")
	}
	if !report.Held {
		t.Error("the identity hold keeps the value for review")
	}
	var promoted bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&promoted),
		"read the row")
	if promoted {
		t.Error("the held value stays provisional")
	}
}

// TestSweepRetentionTags_SparesAcceptedRows pins the retention exemption: an accepted value past the
// window is not even a worklist candidate, while an otherwise identical unaccepted value is removed.
func TestSweepRetentionTags_SparesAcceptedRows(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const rejectCriteria = `{"subject_matter":false,"dimension":false,"person_class":"not_person","atomic":false,"not_form_genre":false}`
	seed := func(t *testing.T, name string, accepted bool) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, created_at = now() - interval '100 days' WHERE id = $1", id); err != nil {
			t.Fatalf("backdate provisional tag: %v", err)
		}
		docID := database.CreateUniqueDocument(t, client.Queries, name+" doc")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		database.MustInsertTagQualityEvent(t, client.Queries, docID, name, rejectCriteria, "reject", analyzer.TagQualityVersion)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag_quality_event SET verdict_at = now() - interval '100 days' WHERE tag_name = $1", name); err != nil {
			t.Fatalf("age the verdict: %v", err)
		}
		if accepted {
			if _, err := client.DB().ExecContext(ctx,
				"UPDATE tag SET accepted_at = now() WHERE id = $1", id); err != nil {
				t.Fatalf("stamp the acceptance: %v", err)
			}
		}
		return id
	}

	expired := seed(t, "expired reject value", false)
	accepted := seed(t, "accepted reject value", true)

	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagReconcile: config.TagReconcileConfig{RetentionDays: 90, MaxRejudge: 10},
	}}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{Skips: map[string]int{}}
	r.sweepRetentionTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Retention.Worklist, 1, "the accepted row never enters the worklist")
	testutil.AssertEqual(t, report.Retention.Removed, 1, "the unaccepted decided non-value is removed")

	var expiredExists, acceptedExists bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tag WHERE id = $1)", expired).Scan(&expiredExists),
		"read the expired row")
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tag WHERE id = $1)", accepted).Scan(&acceptedExists),
		"read the accepted row")
	if expiredExists {
		t.Error("the unaccepted decided non-value is past its retention window")
	}
	if !acceptedExists {
		t.Error("the acceptance keeps the row out of retention")
	}
}

// TestSweepRetentionTags_SparesOldStampHeldRows pins the stamp-agnostic guard: a decided non-value
// whose fold was refused under an older rule set is still review's property after a version bump, so the
// sweep withholds it in apply mode — while an otherwise identical unheld row is removed. Without the
// any-version read the released hold would let the sweep hard-delete the row and its assignments.
func TestSweepRetentionTags_SparesOldStampHeldRows(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	const rejectCriteria = `{"subject_matter":false,"dimension":false,"person_class":"not_person","atomic":false,"not_form_genre":false}`
	seed := func(t *testing.T, name string, held bool) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag SET promoted_at = NULL, created_at = now() - interval '100 days' WHERE id = $1", id); err != nil {
			t.Fatalf("backdate provisional tag: %v", err)
		}
		docID := database.CreateUniqueDocument(t, client.Queries, name+" doc")
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		database.MustInsertTagQualityEvent(t, client.Queries, docID, name, rejectCriteria, "reject", analyzer.TagQualityVersion)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE tag_quality_event SET verdict_at = now() - interval '100 days' WHERE tag_name = $1", name); err != nil {
			t.Fatalf("age the verdict: %v", err)
		}
		if held {
			anchor := name + " anchor"
			database.MustCreateTag(t, client.Queries, anchor)
			if _, err := client.Queries.InsertTagIdentityEvent(ctx, database.InsertTagIdentityEventParams{
				Kind:           tags.IdentityKindFoldGate,
				Candidate:      name,
				Criteria:       []byte(`{"proposed_fold":"` + anchor + `"}`),
				Verdict:        sql.NullString{String: tags.IdentityVerdictRejected, Valid: true},
				RuleSetVersion: "v9",
			}); err != nil {
				t.Fatalf("seed the old-stamp refused fold: %v", err)
			}
		}
		return id
	}

	removed := seed(t, "expired reject unheld", false)
	held := seed(t, "expired reject old hold", true)

	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagReconcile: config.TagReconcileConfig{RetentionDays: 90, MaxRejudge: 10},
	}}
	r := &Reconciler{
		client: client,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	report := &Report{Skips: map[string]int{}}
	r.sweepRetentionTags(ctx, cfg, report)

	testutil.AssertEqual(t, report.Retention.Worklist, 2, "both decided rows are worklist candidates")
	testutil.AssertEqual(t, report.Retention.Held, 1, "the old-stamp hold withholds its row from the sweep")
	testutil.AssertEqual(t, report.Retention.Removed, 1, "the unheld row is still removed")

	var heldExists, removedExists bool
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tag WHERE id = $1)", held).Scan(&heldExists),
		"read the held row")
	testutil.AssertNoError(t,
		client.DB().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tag WHERE id = $1)", removed).Scan(&removedExists),
		"read the unheld row")
	if !heldExists {
		t.Error("a hold minted under an older rule set must survive retention in apply mode")
	}
	if removedExists {
		t.Error("the unheld decided non-value is past its retention window")
	}
}

// TestBuildCompoundWorklist_OperatorStandingNotifiesInsteadOfDemoting pins the composition arm of the
// invariant: a decided drop of an operator-promoted compound is reported, never revoked.
func TestBuildCompoundWorklist_OperatorStandingNotifiesInsteadOfDemoting(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	r := &Reconciler{client: client, logger: testutil.NewTestLogger()}

	database.MustCreateTag(t, client.Queries, "operator drop standing")
	if _, err := client.DB().ExecContext(ctx, `UPDATE tag SET promoted_at = now(),
		standing_source = 'operator' WHERE name = 'operator drop standing'`); err != nil {
		t.Fatalf("set operator standing: %v", err)
	}
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_composition_event
		    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
		VALUES (NULL, $1, '[]'::jsonb, 'drop', $2, $3, now())`,
		tags.StoredName("operator drop standing"), tags.CompositionReasonNoDimension,
		analyzer.TagSplitVersion); err != nil {
		t.Fatalf("seed the decided drop: %v", err)
	}
	allTags, err := client.Queries.ListAllTags(ctx)
	testutil.AssertNoError(t, err, "list tags")

	report := &Report{Skips: map[string]int{}}
	entries := r.buildCompoundWorklist(ctx, allTags, nil, report)

	if len(entries) != 1 {
		t.Fatalf("entries = %v, want the decided drop on operator standing", entries)
	}
	if !entries[0].notify {
		t.Error("a decided drop on operator standing is reported, not revoked")
	}
	if entries[0].demote {
		t.Error("the operator decision outranks the composition journal")
	}
	testutil.AssertEqual(t, entries[0].reason, tags.CompositionReasonNoDimension, "the journal reason")
}

// TestRejudgeStoredName_CompositionOwned pins the re-judge stamp for a decided compound: a passing
// quality answer over a store-existing named-unit keep admits on the composition decision — the row
// carries composition_keep with no dimension key — while the same parts abstention defers a compound
// with no journal row.
func TestRejudgeStoredName_CompositionOwned(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })

	judge := &fakeQualityJudge{quality: []analyzer.TagQualityResult{{
		Index: 0, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassNotPerson,
		Atomic: true, NotFormGenre: true,
	}}}
	r := newQualityJudgeReconciler(t, client, judge)
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagMatcher:     config.TagMatcherConfig{ReduceTargetWords: 4000},
		TagAdjudicator: config.TagAdjudicatorConfig{Enabled: true},
	}}
	seedLiveTag := func(t *testing.T, name string) int64 {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		docID := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, docID, id)
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE document SET text_content = 'a short document about the subject', word_count = 6 WHERE id = $1", docID); err != nil {
			t.Fatalf("seed document text: %v", err)
		}
		return id
	}
	seedOwnedKeep := func(t *testing.T, name string) {
		t.Helper()
		if _, err := client.DB().ExecContext(ctx, `
			INSERT INTO tag_composition_event
			    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
			VALUES (NULL, $1, '[]'::jsonb, 'keep', $2, $3, now())`,
			tags.StoredName(name), tags.CompositionReasonNamedUnit, analyzer.TagSplitVersion); err != nil {
			t.Fatalf("seed decided keep: %v", err)
		}
	}
	// seedDeferredParts writes abstained verdicts for every resolved segment the parts pass reads, so
	// the non-owned branch has one abstention to merge into the deferral and never calls a judge.
	seedDeferredParts := func(t *testing.T, name string) {
		t.Helper()
		parts := tags.ResolvedSegments(name, nil, nil)
		if len(parts) == 0 {
			t.Fatalf("no resolved parts for %q", name)
		}
		for _, part := range parts {
			if _, err := client.DB().ExecContext(ctx, `
				INSERT INTO tag_part_dimension_event
				    (document_id, value, criteria, dimensional, policy_version, verdict_model)
				VALUES (NULL, $1, '{"dimensional":false,"defer":true}'::jsonb, false, $2, 'judge-m')`,
				part, analyzer.TagPartDimensionVersion); err != nil {
				t.Fatalf("seed deferred part %q: %v", part, err)
			}
		}
	}
	readCriteria := func(t *testing.T, name string) analyzer.TagQualityCriteria {
		t.Helper()
		rows, err := client.Queries.LatestTagQualityEventsForNames(ctx,
			database.LatestTagQualityEventsForNamesParams{
				PolicyVersion: analyzer.TagQualityVersion,
				TagNames:      []string{name},
			})
		testutil.AssertNoError(t, err, "read quality rows")
		if len(rows) != 1 {
			t.Fatalf("quality rows for %q = %d, want the re-judged row", name, len(rows))
		}
		var criteria analyzer.TagQualityCriteria
		testutil.AssertNoError(t, json.Unmarshal(rows[0].Criteria, &criteria), "unmarshal criteria")
		return criteria
	}

	t.Run("an owned compound admits on the composition decision", func(t *testing.T) {
		id := seedLiveTag(t, "granite pinnacle")
		seedOwnedKeep(t, "granite pinnacle")

		decision, _, err := r.rejudgeStoredName(ctx, cfg, id, "granite pinnacle")
		testutil.AssertNoError(t, err, "re-judge the owned compound")
		testutil.AssertEqual(t, decision.Outcome, tags.AdmissionAdmit, "the keep decides admission")
		testutil.AssertEqual(t, decision.Reason, tags.ReasonAdmitted, "the admitted reason")

		criteria := readCriteria(t, "granite pinnacle")
		if criteria.CompositionKept == nil || !*criteria.CompositionKept {
			t.Errorf("criteria = %+v, want the composition ownership marker", criteria)
		}
		if criteria.Dimension != nil {
			t.Errorf("criteria = %+v, want no dimension key on an owned row", criteria)
		}
	})

	t.Run("the same parts abstention defers without composition ownership", func(t *testing.T) {
		id := seedLiveTag(t, "silent butte")
		seedDeferredParts(t, "silent butte")

		decision, _, err := r.rejudgeStoredName(ctx, cfg, id, "silent butte")
		testutil.AssertNoError(t, err, "re-judge the undecided compound")
		testutil.AssertEqual(t, decision.Outcome, tags.AdmissionDefer, "the parts abstention defers")
		testutil.AssertEqual(t, decision.Reason, tags.ReasonJudgeDefer, "the merged abstention defers as judge_defer")

		criteria := readCriteria(t, "silent butte")
		if criteria.CompositionKept != nil {
			t.Errorf("criteria = %+v, want no composition ownership marker", criteria)
		}
	})
}

// TestRejudgeComposition_ProxyKeepUnchanged pins the operator re-judge against the sweep's journal
// policy: a fresh row that still rests on the promoted-parts proxy is returned but not journaled, while
// a changed keep journals the one row the reviewer will see.
func TestRejudgeComposition_ProxyKeepUnchanged(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	t.Cleanup(func() { client.DB().Close() })
	logger := testutil.NewTestLogger()

	runner := &tools.Runner{}
	setUnexportedField(t, runner, "logger", log.NewDiscardLogger())
	setUnexportedField(t, runner, "config", &config.Config{
		Enricher: config.EnricherConfig{TagAdjudicator: config.TagAdjudicatorConfig{Timeout: 0}},
	})
	setUnexportedField(t, runner, "tagLexicalGate", sweepStubGate{})
	r := &Reconciler{
		client: client,
		runner: runner,
		tag:    curation.NewTag(client, logger, testutil.NewMockEmbedder()),
		logger: logger,
	}
	cfg := &config.Config{Enricher: config.EnricherConfig{
		TagAdjudicator: config.TagAdjudicatorConfig{Enabled: true},
	}}
	countRows := func(t *testing.T, name string) int {
		t.Helper()
		var n int
		testutil.AssertNoError(t,
			client.DB().QueryRowContext(ctx,
				"SELECT count(*) FROM tag_composition_event WHERE candidate = $1",
				tags.StoredName(name)).Scan(&n),
			"count journal rows")
		return n
	}

	t.Run("an unchanged proxy keep leaves the journal untouched", func(t *testing.T) {
		proxyID := database.MustCreateTag(t, client.Queries, "beacon pinnacle")
		seedPartVerdicts(t, client.Queries, tags.ResolvedSegments("beacon pinnacle", nil, nil), true)
		seedCompoundVerdict(t, client.Queries, "beacon pinnacle", analyzer.TagCompoundNamedUnit)
		stored, err := client.Queries.GetTag(ctx, proxyID)
		testutil.AssertNoError(t, err, "read the proxy fixture")

		row, err := r.rejudgeComposition(ctx, cfg, stored)
		testutil.AssertNoError(t, err, "re-judge composition")
		if row.Reason != tags.CompositionReasonRelationalKeep || !row.ProxyRelationalKeep() {
			t.Fatalf("row = %+v, want an unchanged proxy relational keep", row)
		}
		testutil.AssertEqual(t, countRows(t, stored.Name), 0, "an unchanged proxy keep writes no journal row")
	})

	t.Run("a changed keep journals one row", func(t *testing.T) {
		changedID := database.MustCreateTag(t, client.Queries, "granite butte")
		seedPartVerdicts(t, client.Queries, tags.ResolvedSegments("granite butte", nil, nil), false)
		seedCompoundVerdict(t, client.Queries, "granite butte", analyzer.TagCompoundNamedUnit)
		stored, err := client.Queries.GetTag(ctx, changedID)
		testutil.AssertNoError(t, err, "read the changed fixture")

		row, err := r.rejudgeComposition(ctx, cfg, stored)
		testutil.AssertNoError(t, err, "re-judge composition")
		testutil.AssertEqual(t, row.Reason, tags.CompositionReasonNamedUnit, "the fresh keep reason")
		testutil.AssertEqual(t, countRows(t, stored.Name), 1, "a changed keep journals one row")
	})
}
