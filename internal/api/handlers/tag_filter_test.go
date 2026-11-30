package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

func TestListAuditFlagsFiltersByTagName(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge,
		func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	docID := database.CreateUniqueDocument(t, env.client.Queries, "audit-filter-doc")
	insertFlag := func(tagName string) {
		t.Helper()
		_, err := env.client.Queries.InsertTagCoverageEvent(ctx, database.InsertTagCoverageEventParams{
			DocumentID:      docID,
			TagName:         tagName,
			Class:           string(tags.CoverageMissing),
			Source:          string(tags.CoverageSourceTrigger),
			Verdict:         json.RawMessage("{}"),
			CriteriaVersion: analyzer.TagQualityVersion,
			Action:          string(tags.CoverageActionProposal),
			RuleSetVersion:  "test",
		})
		testutil.AssertNoError(t, err, "insert coverage flag")
	}
	insertFlag("alpha-flag")
	insertFlag("beta-flag")

	get := func(path string) CoverageFlagListResponse {
		t.Helper()
		w := rec()
		h.ListAuditFlags(w, req(t, "GET", path, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var resp CoverageFlagListResponse
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
		return resp
	}

	filtered := get("/api/v1/tags/audit/flags?q=alpha")
	testutil.AssertEqual(t, filtered.Total, int64(1), "total filtered")
	if len(filtered.Results) != 1 || filtered.Results[0].TagName != "alpha-flag" {
		t.Errorf("got %+v, want alpha-flag", filtered.Results)
	}

	all := get("/api/v1/tags/audit/flags")
	testutil.AssertEqual(t, all.Total, int64(2), "total unfiltered")
}

func TestListSplitRulesFiltersByCandidate(t *testing.T) {
	env := newHandlerTestEnv(t)
	ctx := context.Background()
	h := NewTagHandler(env.tagSvc, env.tagIdentity, env.tagAudit, env.tagRejudge,
		func() *config.Config { return config.DefaultConfig("/tmp/test") }, env.logger)

	err := env.client.Queries.UpsertTagOperatorSplit(ctx, database.UpsertTagOperatorSplitParams{
		Candidate: "alpha compound",
		Parts:     []string{"alpha", "compound"},
	})
	testutil.AssertNoError(t, err, "insert alpha rule")
	err = env.client.Queries.UpsertTagOperatorSplit(ctx, database.UpsertTagOperatorSplitParams{
		Candidate: "beta compound",
		Parts:     []string{"beta", "compound"},
	})
	testutil.AssertNoError(t, err, "insert beta rule")

	type listing struct {
		Total   int64               `json:"total"`
		Results []SplitRuleResponse `json:"results"`
	}
	get := func(path string) listing {
		t.Helper()
		w := rec()
		h.ListSplitRules(w, req(t, "GET", path, nil))
		testutil.AssertEqual(t, w.Code, http.StatusOK, "status")
		var page listing
		testutil.AssertNoError(t, json.NewDecoder(w.Body).Decode(&page), "decode")
		return page
	}

	filtered := get("/api/v1/tags/split-rules?q=alpha")
	testutil.AssertEqual(t, filtered.Total, int64(1), "total filtered")
	if len(filtered.Results) != 1 || filtered.Results[0].Candidate != "alpha compound" {
		t.Errorf("got %+v, want alpha compound", filtered.Results)
	}

	all := get("/api/v1/tags/split-rules")
	testutil.AssertEqual(t, all.Total, int64(2), "total unfiltered")
}
