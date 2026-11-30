package curation

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

func TestListFlagsFiltersByTagName(t *testing.T) {
	client := newEnqueueTestClient(t)
	ctx := context.Background()
	audit := NewTagAudit(client.Queries, newCurationEnqueuer(client))

	docID := database.CreateUniqueDocument(t, client.Queries, "audit-filter-doc")
	insertFlag := func(tagName string) {
		t.Helper()
		_, err := client.Queries.InsertTagCoverageEvent(ctx, database.InsertTagCoverageEventParams{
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

	flags, total, err := audit.ListFlags(ctx, "alpha", 10, 0)
	testutil.AssertNoError(t, err, "list flags filtered by alpha")
	testutil.AssertEqual(t, total, int64(1), "total filtered count")
	if len(flags) != 1 || flags[0].TagName != "alpha-flag" {
		t.Errorf("got flags %+v, want alpha-flag", flags)
	}

	flags, total, err = audit.ListFlags(ctx, "FLAG", 10, 0)
	testutil.AssertNoError(t, err, "list flags filtered case-insensitively")
	testutil.AssertEqual(t, total, int64(2), "total case-insensitive count")
	if len(flags) != 2 {
		t.Errorf("got %d flags, want 2", len(flags))
	}

	flags, total, err = audit.ListFlags(ctx, "nomatch", 10, 0)
	testutil.AssertNoError(t, err, "list flags with no match")
	testutil.AssertEqual(t, total, int64(0), "total no-match count")
	if len(flags) != 0 {
		t.Errorf("got %d flags, want 0", len(flags))
	}

	flags, total, err = audit.ListFlags(ctx, "", 10, 0)
	testutil.AssertNoError(t, err, "list flags unfiltered")
	testutil.AssertEqual(t, total, int64(2), "total unfiltered count")
	if len(flags) != 2 {
		t.Errorf("got %d flags, want 2", len(flags))
	}
}
