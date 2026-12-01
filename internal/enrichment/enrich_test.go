package enrichment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

func TestEnrichResultEnvelope(t *testing.T) {
	counts := DocumentCounts{Assignments: 2, Births: 1, Promotions: 1, Rejects: 1, Defers: 1, Splits: 1, Keeps: 1, Drops: 1}

	t.Run("round trip preserves the counts", func(t *testing.T) {
		payload, err := marshalEnrichResult(json.RawMessage(`{"prompt_tokens":7}`), counts)
		if err != nil {
			t.Fatalf("marshalEnrichResult: %v", err)
		}
		got, ok := CountsFromResult(payload)
		if !ok {
			t.Fatal("CountsFromResult rejected a fresh envelope")
		}
		if got != counts {
			t.Errorf("counts = %+v, want %+v", got, counts)
		}
	})

	t.Run("nil stats serializes as null and still decodes", func(t *testing.T) {
		payload, err := marshalEnrichResult(nil, counts)
		if err != nil {
			t.Fatalf("marshalEnrichResult: %v", err)
		}
		if !strings.Contains(string(payload), `"stats":null`) {
			t.Errorf("payload = %s, want stats null", payload)
		}
		if _, ok := CountsFromResult(payload); !ok {
			t.Error("CountsFromResult rejected a nil-stats envelope")
		}
	})

	t.Run("pre-envelope payload yields no counts", func(t *testing.T) {
		if _, ok := CountsFromResult(json.RawMessage(`{"prompt_tokens":7}`)); ok {
			t.Error("the bare stats payload written before the envelope must not decode as counts")
		}
	})

	t.Run("undecodable payload yields no counts", func(t *testing.T) {
		if _, ok := CountsFromResult(json.RawMessage(`{not json`)); ok {
			t.Error("an undecodable payload must not decode as counts")
		}
	})

	t.Run("stats that are not valid JSON fail the marshal", func(t *testing.T) {
		payload, err := marshalEnrichResult(json.RawMessage(`{broken`), counts)
		if err == nil {
			t.Fatal("invalid stats must fail the marshal instead of storing a payload without them")
		}
		if payload != nil {
			t.Errorf("payload = %s, want nil on failure", payload)
		}
	})
}

func TestDocumentCounts(t *testing.T) {
	results := []types.CreateResult[database.Tag]{
		{Status: types.Created},
		{Status: types.Created},
		{Status: types.Conflict},
		{Status: types.Apply},
	}
	decisions := map[string]tags.AdmissionDecision{
		"admitted": {Outcome: tags.AdmissionAdmit, Reason: tags.ReasonAdmitted},
		"deferred": {Outcome: tags.AdmissionDefer, Reason: tags.ReasonSingleSignal},
	}
	rejected := map[string]bool{"first drop": true, "second drop": true}
	rows := []tags.CompositionRow{
		{Disposition: tags.CompositionSplit},
		{Disposition: tags.CompositionSplit},
		{Disposition: tags.CompositionKeep},
		{Disposition: tags.CompositionDrop},
	}

	got := documentCounts(results, []int64{7, 8}, []string{"seeded"}, decisions, rejected, rows)
	want := DocumentCounts{
		Assignments: 2,
		Births:      2,
		Promotions:  1,
		Rejects:     2,
		Defers:      1,
		Splits:      2,
		Keeps:       1,
		Drops:       1,
	}
	if got != want {
		t.Errorf("documentCounts() = %+v, want %+v", got, want)
	}

	// the quality layer off must leave its fields zero, not misread nil
	off := documentCounts(results, []int64{7}, nil, nil, nil, nil)
	wantOff := DocumentCounts{Assignments: 1, Births: 2}
	if off != wantOff {
		t.Errorf("documentCounts() with the quality layer off = %+v, want %+v", off, wantOff)
	}
}

func TestDocumentCountsAdd(t *testing.T) {
	left := DocumentCounts{Assignments: 1, Births: 2, Promotions: 3, Rejects: 4, Defers: 5, Splits: 6, Keeps: 7, Drops: 8}
	right := DocumentCounts{Assignments: 10, Births: 20, Promotions: 30, Rejects: 40, Defers: 50, Splits: 60, Keeps: 70, Drops: 80}

	left.Add(right)

	want := DocumentCounts{Assignments: 11, Births: 22, Promotions: 33, Rejects: 44, Defers: 55, Splits: 66, Keeps: 77, Drops: 88}
	if left != want {
		t.Errorf("Add() = %+v, want %+v", left, want)
	}
}

// TestCompositionKeptNames pins what the quality gate stamps as owned: a row decides ownership by
// disposition and reason alone (reading-independent, like the admission ladder), mapped through the plan
// outputs, so a split-degrade rewrite out of the decided set quietly drops out of the stamp.
func TestCompositionKeptNames(t *testing.T) {
	rows := []tags.CompositionRow{
		{Candidate: "cold war", Disposition: tags.CompositionKeep, Reason: tags.CompositionReasonNamedUnit},
		{Candidate: "iron curtain", Disposition: tags.CompositionKeep, Reason: tags.CompositionReasonRelationalKeep},
		{Candidate: "berlin wall", Disposition: tags.CompositionSplit, Reason: tags.CompositionReasonPartialParts},
		{Candidate: "wall street", Disposition: tags.CompositionDrop, Reason: tags.CompositionReasonNoDimension},
	}

	t.Run("decided keeps map through the plan outputs", func(t *testing.T) {
		got := compositionKeptNames(rows, map[string]string{"cold war": "Cold War", "iron curtain": "Iron Curtain"})
		if len(got) != 2 {
			t.Fatalf("compositionKeptNames() = %v, want 2 owned names", got)
		}
		if _, ok := got["Cold War"]; !ok {
			t.Errorf("compositionKeptNames() = %v, want the renamed named unit", got)
		}
		if _, ok := got["Iron Curtain"]; !ok {
			t.Errorf("compositionKeptNames() = %v, want the relational keep", got)
		}
	})

	t.Run("rewritten and dropped rows never mark ownership", func(t *testing.T) {
		got := compositionKeptNames(rows, map[string]string{})
		if _, ok := got[textnorm.NormalizeTag("berlin wall")]; ok {
			t.Errorf("compositionKeptNames() = %v, want no partial-parts keep", got)
		}
		if _, ok := got[textnorm.NormalizeTag("wall street")]; ok {
			t.Errorf("compositionKeptNames() = %v, want no dropped candidate", got)
		}
	})

	t.Run("no rows means no owned names", func(t *testing.T) {
		if got := compositionKeptNames(nil, map[string]string{"cold war": "Cold War"}); len(got) != 0 {
			t.Errorf("compositionKeptNames(nil) = %v, want empty", got)
		}
	})
}

// barMatcher answers Match with a fixed candidate list so the test controls
// every similarity the injection bar sees.
type barMatcher struct {
	matches []matcher.Candidate
}

func (m *barMatcher) Match(context.Context, string, string) ([]matcher.Candidate, error) {
	return m.matches, nil
}

func (m *barMatcher) Rank(context.Context, string, []string) ([]matcher.RankResult, error) {
	return nil, nil
}

func (m *barMatcher) Close() {}

func (m *barMatcher) Name() string { return "bar-matcher" }

// suggestionRecorder stands in for the content analyzer and stops the
// enricher at the emission seam, recording what the bar let through.
type suggestionRecorder struct {
	calls       int
	suggestions []string
}

func (r *suggestionRecorder) Analyze(_ context.Context, _ string, _, _ []analyzer.TypeRef, tagSuggestions []string) (*analyzer.AnalysisResult, error) {
	r.calls++
	r.suggestions = append([]string(nil), tagSuggestions...)
	return nil, errors.New("analysis stops at the suggestion seam")
}

func (r *suggestionRecorder) AnalyzeDocType(context.Context, *analyzer.AnalysisResult, string, []analyzer.TypeRef, analyzer.DocMetadata) (string, error) {
	return "", nil
}

func (r *suggestionRecorder) Endpoint() (string, string) {
	return "", ""
}

// TestEnrich_SuggestionInjectionBar drives one enrichment pass to the
// analysis seam and asserts what the matcher suggestions the injection bar
// let through, including the designed empty result when nothing clears it.
func TestEnrich_SuggestionInjectionBar(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	logger := log.NewDiscardLogger()

	newEnricher := func(t *testing.T, bar float64, matches []matcher.Candidate) (*Enricher, *suggestionRecorder) {
		t.Helper()
		client := database.NewTestClient(t)
		cfg := &config.Config{
			Enricher: config.EnricherConfig{
				TagMatcher: config.TagMatcherConfig{MinSuggestionSimilarity: bar, TopN: 15},
			},
		}
		recorder := &suggestionRecorder{}
		e := NewEnricher(cfg, logger, client, curation.NewTag(client, logger, nil), &barMatcher{matches: matches})
		setUnexportedField(t, e.runner, "contentAnalyzer", recorder)
		return e, recorder
	}
	doc := database.Document{
		DocumentID:  "suggestion-bar-doc",
		StoragePath: "suggestion-bar.pdf",
		TextContent: sql.NullString{String: "short text about spudger repair", Valid: true},
		WordCount:   6,
	}
	run := func(t *testing.T, e *Enricher) error {
		t.Helper()
		_, _, err := e.Enrich(context.Background(), doc, task.NoopProgress)
		return err
	}

	t.Run("only matches at or above the bar reach the emission seam", func(t *testing.T) {
		e, recorder := newEnricher(t, 0.55, []matcher.Candidate{
			{Tag: "bar keep candidate", Similarity: 0.61},
			{Tag: "bar drop one", Similarity: 0.53},
			{Tag: "bar drop two", Similarity: 0.44},
		})

		err := run(t, e)

		if err == nil {
			t.Error("the recorder's stop error must surface from Enrich")
		}
		if recorder.calls == 0 {
			t.Fatal("the analysis stage was never reached")
		}
		if want := []string{"bar keep candidate"}; !slices.Equal(recorder.suggestions, want) {
			t.Errorf("suggestions = %v, want the above-bar match %v", recorder.suggestions, want)
		}
	})

	t.Run("nothing clears the bar and an empty list is injected", func(t *testing.T) {
		e, recorder := newEnricher(t, 0.55, []matcher.Candidate{
			{Tag: "bar drop one", Similarity: 0.50},
			{Tag: "bar drop two", Similarity: 0.44},
		})

		err := run(t, e)

		if err == nil {
			t.Error("the recorder's stop error must surface from Enrich")
		}
		if recorder.calls == 0 {
			t.Fatal("the analysis stage was never reached")
		}
		if len(recorder.suggestions) != 0 {
			t.Errorf("suggestions = %v, want none when every match is below the bar", recorder.suggestions)
		}
	})
}

// setUnexportedField injects a runner capability the constructor cannot
// build in a test: the runner fields live in package tools.
func setUnexportedField(t *testing.T, target any, fieldName string, value any) {
	t.Helper()
	v := reflect.ValueOf(target).Elem().FieldByName(fieldName)
	if !v.IsValid() {
		t.Fatalf("field %q not found", fieldName)
	}
	reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}

func TestCreditPause(t *testing.T) {
	creditErr := &analyzer.InsufficientCreditsError{Provider: "test", HTTPStatus: 402}
	tests := []struct {
		name      string
		pauseFlag bool
		err       error
		wantNil   bool
		wantPause bool
	}{
		{"credit exhaustion pauses the batch when enabled", true, creditErr, false, true},
		{"credit exhaustion only fails the task when disabled", false, creditErr, false, false},
		{"other errors never pause", true, errors.New("boom"), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &Enricher{config: &config.Config{
				Enricher: config.EnricherConfig{
					ContentAnalyzer: config.ContentAnalyzerConfig{PauseOnCreditError: tt.pauseFlag},
				},
			}}

			te := e.creditPause("req-1", tt.err)
			if tt.wantNil {
				if te != nil {
					t.Fatalf("creditPause() = %+v, want nil for a non-credit error", te)
				}
				return
			}
			if te == nil {
				t.Fatal("creditPause() = nil, want the batch pause task error")
			}
			if te.ReqID != "req-1" {
				t.Errorf("ReqID = %q, want req-1", te.ReqID)
			}
			if te.PauseBatch != tt.wantPause {
				t.Errorf("PauseBatch = %t, want %t", te.PauseBatch, tt.wantPause)
			}
			if !strings.Contains(te.Err.Error(), "LLM credit exhausted (test)") {
				t.Errorf("Err = %q, want the provider-tagged credit message", te.Err.Error())
			}
		})
	}
}

// TestPromoteEligible_CompositionHold pins D24 on the enrichment promotion path: a compound whose composition
// verdict withholds promotion stays provisional in the same run where otherwise identical candidates
// promote — one with no composition row, one carrying the released reconstructible named-unit keep —
// so the hold alone decides between them.
func TestPromoteEligible_CompositionHold(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	logger := log.NewDiscardLogger()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	e := NewEnricher(&config.Config{Enricher: config.EnricherConfig{TagReconcile: config.TagReconcileConfig{RecurrenceFloor: 10}}}, logger, client, curation.NewTag(client, logger, nil), &barMatcher{})

	admit := tags.AdmissionDecision{Outcome: tags.AdmissionAdmit, Reason: tags.ReasonAdmitted}
	seedCandidate := func(name string) types.CreateResult[database.Tag] {
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		for range 10 {
			database.MustAddDocumentTag(t, client.Queries, database.CreateUniqueDocument(t, client.Queries, name), id)
		}
		return types.CreateResult[database.Tag]{Entity: database.Tag{ID: id, Name: name}, Status: types.Created}
	}
	held := seedCandidate("held split compound")
	free := seedCandidate("free split compound")
	gray := seedCandidate("gray named unit compound")

	eventDoc := database.CreateUniqueDocument(t, client.Queries, "composition-hold-event")
	if _, err := client.DB().ExecContext(ctx, `
		INSERT INTO tag_composition_event
		    (document_id, candidate, parts, disposition, reason, criteria_version, created_at)
		VALUES ($1, $2, '[]'::jsonb, 'keep', $3, $4, now()),
		       ($1, $5, '[]'::jsonb, 'keep', $6, $4, now())`,
		eventDoc, held.Entity.Name, tags.CompositionReasonSplitDefer, analyzer.TagSplitVersion,
		gray.Entity.Name, tags.CompositionReasonNamedUnitReconstructible); err != nil {
		t.Fatalf("seed composition events: %v", err)
	}

	promoted := e.promoteEligible(ctx, client.Queries,
		[]types.CreateResult[database.Tag]{held, free, gray},
		map[string]tags.AdmissionDecision{
			held.Entity.Name: admit, free.Entity.Name: admit, gray.Entity.Name: admit,
		},
		"composition-hold-test")

	if want := []string{free.Entity.Name, gray.Entity.Name}; !slices.Equal(promoted, want) {
		t.Fatalf("promoted = %v, want %v (the composition hold alone must decide)", promoted, want)
	}
	assertPromoted := func(label string, id int64, want bool) {
		t.Helper()
		var got bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&got); err != nil {
			t.Fatalf("%s: read promoted state: %v", label, err)
		}
		if got != want {
			t.Errorf("%s: promoted = %v, want %v", label, got, want)
		}
	}
	assertPromoted("held compound", held.Entity.ID, false)
	assertPromoted("free compound", free.Entity.ID, true)
	assertPromoted("reconstructible named unit", gray.Entity.ID, true)
}

// TestPromoteEligible_ConfigurableFloor pins the enrichment path's read of the configured floor: at a
// floor of 3 a candidate with three documents promotes and one with two does not — the shipped default
// of 10 would leave both provisional.
func TestPromoteEligible_ConfigurableFloor(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	logger := log.NewDiscardLogger()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	e := NewEnricher(&config.Config{Enricher: config.EnricherConfig{
		TagReconcile: config.TagReconcileConfig{RecurrenceFloor: 3},
	}}, logger, client, curation.NewTag(client, logger, nil), &barMatcher{})

	admit := tags.AdmissionDecision{Outcome: tags.AdmissionAdmit, Reason: tags.ReasonAdmitted}
	seed := func(name string, docs int) types.CreateResult[database.Tag] {
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		for range docs {
			database.MustAddDocumentTag(t, client.Queries, database.CreateUniqueDocument(t, client.Queries, name), id)
		}
		return types.CreateResult[database.Tag]{Entity: database.Tag{ID: id, Name: name}, Status: types.Created}
	}
	above := seed("above configured floor", 3)
	below := seed("below configured floor", 2)

	promoted := e.promoteEligible(ctx, client.Queries,
		[]types.CreateResult[database.Tag]{above, below},
		map[string]tags.AdmissionDecision{above.Entity.Name: admit, below.Entity.Name: admit},
		"configurable-floor-test")

	if want := []string{above.Entity.Name}; !slices.Equal(promoted, want) {
		t.Fatalf("promoted = %v, want %v: the configured floor of 3 must decide", promoted, want)
	}
	for _, tc := range []struct {
		label string
		id    int64
		want  bool
	}{
		{"above the floor", above.Entity.ID, true},
		{"below the floor", below.Entity.ID, false},
	} {
		var got bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", tc.id).Scan(&got); err != nil {
			t.Fatalf("%s: read promoted state: %v", tc.label, err)
		}
		if got != tc.want {
			t.Errorf("%s: promoted = %v, want %v", tc.label, got, tc.want)
		}
	}
}

// TestPromoteEligible_Acceptance pins the enrichment promotion path's half of the operator
// acceptance: two floor-mass candidates carrying the same cached defer verdict differ only in the
// acceptance stamp, and only the accepted one promotes — without the stamp the deferred value never
// reaches the promotion path no matter its mass.
func TestPromoteEligible_Acceptance(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	logger := log.NewDiscardLogger()
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	e := NewEnricher(&config.Config{Enricher: config.EnricherConfig{TagReconcile: config.TagReconcileConfig{RecurrenceFloor: 10}}}, logger, client, curation.NewTag(client, logger, nil), &barMatcher{})

	const deferCriteria = `{"subject_matter":true,"dimension":true,"person_class":"not_person","atomic":true,"not_form_genre":false}`
	seed := func(t *testing.T, name string, accepted bool) types.CreateResult[database.Tag] {
		t.Helper()
		id := database.MustCreateTag(t, client.Queries, name)
		if _, err := client.DB().ExecContext(ctx, "UPDATE tag SET promoted_at = NULL WHERE id = $1", id); err != nil {
			t.Fatalf("set provisional: %v", err)
		}
		verdictDoc := database.CreateUniqueDocument(t, client.Queries, name)
		database.MustAddDocumentTag(t, client.Queries, verdictDoc, id)
		for i := 1; i < 10; i++ {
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
		entity := database.Tag{ID: id, Name: name}
		if accepted {
			if _, err := client.DB().ExecContext(ctx,
				"UPDATE tag SET accepted_at = now() WHERE id = $1", id); err != nil {
				t.Fatalf("stamp acceptance: %v", err)
			}
			entity.AcceptedAt = sql.NullTime{Time: time.Now(), Valid: true}
		}
		return types.CreateResult[database.Tag]{Entity: entity, Status: types.Created}
	}

	unaccepted := seed(t, "enrich unaccepted defer", false)
	accepted := seed(t, "enrich accepted defer", true)

	promoted := e.promoteEligible(ctx, client.Queries,
		[]types.CreateResult[database.Tag]{unaccepted, accepted},
		map[string]tags.AdmissionDecision{}, "acceptance-test")

	if want := []string{accepted.Entity.Name}; !slices.Equal(promoted, want) {
		t.Fatalf("promoted = %v, want %v (only the accepted defer promotes)", promoted, want)
	}
	assertPromoted := func(label string, id int64, want bool) {
		t.Helper()
		var got bool
		if err := client.DB().QueryRowContext(ctx,
			"SELECT promoted_at IS NOT NULL FROM tag WHERE id = $1", id).Scan(&got); err != nil {
			t.Fatalf("%s: read promoted state: %v", label, err)
		}
		if got != want {
			t.Errorf("%s: promoted = %v, want %v", label, got, want)
		}
	}
	assertPromoted("unaccepted defer", unaccepted.Entity.ID, false)
	assertPromoted("accepted defer", accepted.Entity.ID, true)
}

// TestPruneRejectedParts pins the keep-row half of the part-rejection rule: a kept compound stands whole
// and records only the parts it actually applies, each resolved through the plan's output names before the
// rejection test — the same mapping the split-degrade check reads — while a surviving part keeps the
// emitted spelling rather than being rewritten to its output name.
func TestPruneRejectedParts(t *testing.T) {
	outputs := map[string]string{textnorm.NormalizeTag("Labour"): "labor"}
	tests := []struct {
		name     string
		parts    []string
		outputs  map[string]string
		rejected map[string]bool
		want     []string
	}{
		{name: "no parts leaves the row empty", parts: nil, want: nil},
		{
			name:  "an unrejected part is recorded verbatim",
			parts: []string{"economy"},
			want:  []string{"economy"},
		},
		{
			name:     "a rejected part drops out of what the keep applies",
			parts:    []string{"economy", "addition"},
			rejected: map[string]bool{"addition": true},
			want:     []string{"economy"},
		},
		{
			name:     "a part rejected under its plan output name drops",
			parts:    []string{"Labour"},
			outputs:  outputs,
			rejected: map[string]bool{"labor": true},
			want:     []string{},
		},
		{
			name:    "a surviving part records its applied output name",
			parts:   []string{"Labour"},
			outputs: outputs,
			want:    []string{"labor"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pruneRejectedParts(tt.parts, tt.outputs, tt.rejected)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("pruneRejectedParts(%v) = %v, want %v", tt.parts, got, tt.want)
			}
		})
	}
}

// TestApplyPartialKeep pins the keep-row re-registration rule: a kept compound whose stored name the
// plan already aliases onto another tag is skipped whole — it must not re-register, because that
// registration would resolve onto the row the alias action deletes in the same transaction — while a
// compound outside the plan's alias actions registers and joins the emitted tags.
func TestApplyPartialKeep(t *testing.T) {
	e := &Enricher{}

	t.Run("a compound covered by a plan alias is not re-registered", func(t *testing.T) {
		plan := &tags.Plan{
			Aliases: []tags.AliasAction{{AliasName: "military organization", Canonical: "military"}},
		}
		analysis := &tools.ContentAnalysisResult{}

		if got := e.applyPartialKeep(plan, analysis, "military organization"); got != "" {
			t.Errorf("applyPartialKeep() = %q, want an empty name for the skipped alias", got)
		}

		if len(plan.Registrations) != 0 {
			t.Errorf("registrations = %+v, want none for a compound the plan aliases", plan.Registrations)
		}
		if len(analysis.Tags) != 0 {
			t.Errorf("emitted tags = %v, want none for a compound the plan aliases", analysis.Tags)
		}
	})

	t.Run("a compound outside the plan aliases registers and joins the emitted tags", func(t *testing.T) {
		plan := &tags.Plan{
			Aliases: []tags.AliasAction{{AliasName: "unrelated alias", Canonical: "unrelated"}},
		}
		analysis := &tools.ContentAnalysisResult{}

		if got := e.applyPartialKeep(plan, analysis, "civil war"); got != "civil war" {
			t.Errorf("applyPartialKeep() = %q, want the registered stored name", got)
		}

		if len(plan.Registrations) != 1 {
			t.Fatalf("registrations = %+v, want the compound registered", plan.Registrations)
		}
		reg := plan.Registrations[0]
		if reg.Input != "civil war" || reg.Name != "civil war" || reg.Disposition != tags.DispositionRegister {
			t.Errorf("registration = %+v, want input and name civil war under a register disposition", reg)
		}
		if want := []string{"civil war"}; !slices.Equal(analysis.Tags, want) {
			t.Errorf("emitted tags = %v, want %v", analysis.Tags, want)
		}
	})
}

func TestKBLineage(t *testing.T) {
	analyzerNames := map[string]bool{"plug in": true}
	kbInjected := map[string]bool{
		"hymenopterous insect": true,
		"plug in":              true,
		"stored compound":      true,
		"database engine":      true,
	}
	rows := []tags.CompositionRow{
		{Candidate: "hymenopterous insect", Disposition: tags.CompositionKeep, Parts: []string{"insect"}},
		{
			Candidate:   "database engine",
			Disposition: tags.CompositionSplit,
			Parts:       []string{"database", "engine"},
		},
		{Candidate: "plug in", Disposition: tags.CompositionKeep, Parts: []string{"plug", "in"}},
		{Candidate: "review database", Disposition: tags.CompositionKeep, Parts: []string{"review", "database"}},
	}
	alongside := map[string][]string{
		"hymenopterous insect": {"insect"},
		"stored compound":      {"kept", "part"},
	}

	descended, splitParts := kbLineage(analyzerNames, kbInjected, rows, alongside)
	wantDescended := []string{"hymenopterous insect", "insect", "database engine", "engine", "kept", "part"}

	for _, name := range wantDescended {
		if !descended[name] {
			t.Errorf("descended[%q] = false, want the KB names and every part they apply", name)
		}
	}
	for _, name := range []string{"plug in", "plug", "in", "review"} {
		if descended[name] {
			t.Errorf("descended[%q] = true, want no KB flag on analyzer emissions or parts", name)
		}
	}
	if descended["database"] {
		t.Errorf("descended[%q] = true, want the exception for a KB part that survives analyzer-side", "database")
	}
	for _, name := range []string{"database", "engine"} {
		if !splitParts[name] {
			t.Errorf("splitParts[%q] = false, want every split component kept for the split origin", name)
		}
	}
	for _, name := range []string{"insect", "plug", "kept"} {
		if splitParts[name] {
			t.Errorf("splitParts[%q] = true, want alongside parts out of the split origin stamp", name)
		}
	}
}

// stubEnrichAnalyzer returns one fixed analysis result so the full enrichment path runs against a
// controlled tag list instead of an LLM.
type stubEnrichAnalyzer struct{ result *analyzer.AnalysisResult }

func (s *stubEnrichAnalyzer) Analyze(context.Context, string, []analyzer.TypeRef, []analyzer.TypeRef, []string) (*analyzer.AnalysisResult, error) {
	return s.result, nil
}

func (s *stubEnrichAnalyzer) AnalyzeDocType(context.Context, *analyzer.AnalysisResult, string, []analyzer.TypeRef, analyzer.DocMetadata) (string, error) {
	return "", nil
}

func (s *stubEnrichAnalyzer) Endpoint() (string, string) { return "test", "judge-model" }

// stubEnrichJudge answers every judged tag pass locally: a composition split whose first part fails the
// quality rubric, and a configurable rubric answer for the re-kept compound itself.
type stubEnrichJudge struct{ compoundAdmit bool }

func (s *stubEnrichJudge) Adjudicate(context.Context, []analyzer.TagPairEvidence) ([]analyzer.TagVerdictResult, error) {
	return nil, nil
}

func (s *stubEnrichJudge) JudgeTagConflicts(context.Context, []analyzer.TagConflictCandidate) ([]analyzer.TagConflictResult, error) {
	return nil, nil
}

func (s *stubEnrichJudge) JudgeTagPhraseFolds(context.Context, []analyzer.TagPhraseFoldCandidate) ([]analyzer.TagPhraseFoldResult, error) {
	return nil, nil
}

func (s *stubEnrichJudge) JudgeTagIdentity(context.Context, []analyzer.TagIdentityCandidate) ([]analyzer.TagIdentityResult, error) {
	return nil, nil
}

func (s *stubEnrichJudge) JudgeTagRelations(context.Context, []analyzer.TagRelationCandidate) ([]analyzer.TagRelationResult, error) {
	return nil, nil
}

func (s *stubEnrichJudge) JudgeTagParts(_ context.Context, values []string) ([]analyzer.TagPartResult, error) {
	out := make([]analyzer.TagPartResult, len(values))
	for i, value := range values {
		out[i] = analyzer.TagPartResult{Index: i, Dimensional: true, Defer: value == ""}
	}
	return out, nil
}

func (s *stubEnrichJudge) JudgeTagCompounds(_ context.Context, candidates []string) ([]analyzer.TagCompoundResult, error) {
	out := make([]analyzer.TagCompoundResult, len(candidates))
	for i := range candidates {
		out[i] = analyzer.TagCompoundResult{Index: i, Status: analyzer.TagCompoundComposition}
	}
	return out, nil
}

func (s *stubEnrichJudge) JudgeTagTranslations(_ context.Context, values []string) ([]analyzer.TagTranslationResult, error) {
	out := make([]analyzer.TagTranslationResult, len(values))
	for i, value := range values {
		out[i] = analyzer.TagTranslationResult{Index: i, Translation: value}
	}
	return out, nil
}

func (s *stubEnrichJudge) JudgeTagQuality(_ context.Context, _ string, candidates []analyzer.TagQualityCandidate) ([]analyzer.TagQualityResult, error) {
	out := make([]analyzer.TagQualityResult, len(candidates))
	for i, candidate := range candidates {
		out[i] = analyzer.TagQualityResult{
			Index: i, SubjectMatter: true, Dimension: true, PersonClass: types.PersonClassNotPerson,
			Atomic: true, NotFormGenre: true,
		}
		if candidate.Term == "quartz" || (candidate.Term == "quartz widget" && !s.compoundAdmit) {
			out[i].SubjectMatter, out[i].Dimension, out[i].Atomic, out[i].NotFormGenre = false, false, false, false
			out[i].PersonClass = types.PersonClassRealIndividual
		}
	}
	return out, nil
}

func (s *stubEnrichJudge) JudgeTagAudit(context.Context, string, []analyzer.TagAuditCandidate) ([]analyzer.TagAuditResult, error) {
	return nil, nil
}

// a partial-parts keep: whether the in-run gate admits or rejects it, a verdict row must exist before
// persist, and a rejected compound must leave neither a tag row nor a document assignment.
func TestEnrich_ReKeptCompoundIsJudgedInline(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	const compound = "quartz widget"
	tests := []struct {
		name        string
		compoundOk  bool
		wantCreated bool
		wantOutcome string
	}{
		{"reject drops the compound before persist", false, false, "reject"},
		{"admit creates the compound with a verdict", true, true, "admit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := database.NewTestClient(t)
			database.ResetTestDatabase(client.DB())
			ctx := context.Background()
			logger := log.NewDiscardLogger()
			cfg := &config.Config{Enricher: config.EnricherConfig{
				TagAdjudicator: config.TagAdjudicatorConfig{
					Enabled: true, Llm: config.LlmConfig{Provider: "test", Model: "judge-model"},
				},
				TagQuality: config.TagQualityConfig{
					Enabled: true, Llm: config.LlmConfig{Provider: "test", Model: "judge-model"},
				},
				TagReconcile: config.TagReconcileConfig{RecurrenceFloor: 10},
			}}
			e := NewEnricher(cfg, logger, client, curation.NewTag(client, logger, testutil.NewMockEmbedder()), &barMatcher{})
			judge := &stubEnrichJudge{compoundAdmit: tc.compoundOk}
			setUnexportedField(t, e.runner, "contentAnalyzer", &stubEnrichAnalyzer{result: &analyzer.AnalysisResult{
				Title: "Language reference", DocType: "book", Language: "eng",
				Tags:       []string{compound},
				TagDetails: []analyzer.TagDetail{{Term: compound, Category: analyzer.TagCategoryTopic}},
			}})
			setUnexportedField(t, e.runner, "tagAdjudicator", judge)
			setUnexportedField(t, e.runner, "tagLexicalGate", judge)
			setUnexportedField(t, e.runner, "tagQualityJudge", judge)

			docID := database.CreateUniqueDocument(t, client.Queries, "rekept-compound")
			doc := database.Document{
				ID: docID, DocumentID: fmt.Sprintf("rekept-compound-%d", docID),
				StoragePath: "rekept-compound.pdf", WordCount: 100,
				TextContent: sql.NullString{String: "a reference about language", Valid: true},
			}
			if _, _, err := e.Enrich(ctx, doc, task.NoopProgress); err != nil {
				t.Fatalf("Enrich: %v", err)
			}

			rows, err := client.Queries.LatestTagQualityEventsForNames(ctx, database.LatestTagQualityEventsForNamesParams{
				PolicyVersion: analyzer.TagQualityVersion, TagNames: []string{compound},
			})
			if err != nil {
				t.Fatalf("read quality events: %v", err)
			}
			if len(rows) != 1 {
				t.Fatalf("quality rows for %q = %d, want 1 (a clean run must judge the re-kept compound)", compound, len(rows))
			}
			if got := rows[0].Outcome.String; got != tc.wantOutcome {
				t.Errorf("quality outcome = %q, want %q", got, tc.wantOutcome)
			}
			var exists bool
			if err := client.DB().QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM tag WHERE name = $1)", compound).Scan(&exists); err != nil {
				t.Fatalf("read tag row: %v", err)
			}
			if exists != tc.wantCreated {
				t.Errorf("tag row exists = %t, want %t", exists, tc.wantCreated)
			}
			var reason string
			if err := client.DB().QueryRowContext(ctx,
				"SELECT reason FROM tag_composition_event WHERE candidate = $1 AND disposition = 'keep' LIMIT 1",
				compound).Scan(&reason); err != nil {
				t.Fatalf("read composition keep row: %v", err)
			}
			if reason != tags.CompositionReasonPartialParts {
				t.Errorf("composition reason = %q, want %q", reason, tags.CompositionReasonPartialParts)
			}
		})
	}
}

// TestApplyRuleGuard_SubstitutesRuledLandings pins the post-identity guard: a plan landing that resolves
// onto a compound carrying a recorded operator split rule — a store-anchored fold or an alias — is replaced
// by plain registrations for the rule's parts, the landing leaves the emitted list, and the ruled
// canonical's alias action is withdrawn. The plans model the registrations PlanIdentity mints for those
// landings.
func TestApplyRuleGuard_SubstitutesRuledLandings(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	client := database.NewTestClient(t)
	database.ResetTestDatabase(client.DB())
	ctx := context.Background()
	logger := log.NewDiscardLogger()
	e := NewEnricher(&config.Config{}, logger, client, curation.NewTag(client, logger, testutil.NewMockEmbedder()), &barMatcher{})

	if err := client.Queries.UpsertTagOperatorSplit(ctx, database.UpsertTagOperatorSplitParams{
		Candidate: tags.StoredName("politics"),
		Parts:     []string{"polity", "governance"},
	}); err != nil {
		t.Fatalf("seed operator rule: %v", err)
	}
	t.Cleanup(func() {
		if _, err := client.Queries.DeleteTagOperatorSplit(ctx, tags.StoredName("politics")); err != nil {
			t.Errorf("cleanup operator rule: %v", err)
		}
	})

	tests := []struct {
		name  string
		names []string
		plan  tags.Plan
	}{
		{
			name:  "a fold landing onto the ruled name is substituted",
			names: []string{"political"},
			plan: tags.Plan{Registrations: []tags.Registration{{
				Input: "political", Name: "political", Resolved: "politics", Disposition: tags.DispositionApply,
			}}},
		},
		{
			name:  "an alias onto the ruled name is withdrawn",
			names: []string{"politics"},
			plan: tags.Plan{
				Registrations: []tags.Registration{{
					Input: "loser", Resolved: "politics", Disposition: tags.DispositionAlias,
				}},
				Aliases: []tags.AliasAction{{AliasName: "loser", Canonical: "politics"}},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := tc.plan
			got, err := e.applyRuleGuard(ctx, &plan, tc.names, "")
			if err != nil {
				t.Fatalf("applyRuleGuard: %v", err)
			}
			if want := []string{"polity", "governance"}; !reflect.DeepEqual(got, want) {
				t.Errorf("guarded names = %v, want the ruled name's parts %v", got, want)
			}
			if len(plan.Registrations) != 2 {
				t.Fatalf("registrations = %d, want one plain registration per applied part", len(plan.Registrations))
			}
			for i, want := range []string{"polity", "governance"} {
				reg := plan.Registrations[i]
				if reg.Input != want || reg.Name != want || reg.Disposition != tags.DispositionRegister {
					t.Errorf("registration %d = %+v, want a plain registration for %q", i, reg, want)
				}
			}
			if len(plan.Aliases) != 0 {
				t.Errorf("aliases = %v, want the ruled canonical's action withdrawn", plan.Aliases)
			}
		})
	}
}
