package tags

import (
	"testing"

	"github.com/wgomg/edub-kushim/internal/matcher"
)

func mkResult(cands ...matcher.Candidate) matcher.RankResult {
	return matcher.RankResult{Candidates: cands}
}

func cand(tag string, sim float64) matcher.Candidate {
	return matcher.Candidate{Tag: tag, Similarity: sim}
}

func TestEvaluate(t *testing.T) {
	tests := []struct {
		name    string
		queries []string
		ranked  []matcher.RankResult
		want    []PolicyDecision
	}{
		{
			name:    "short slice falls back to query",
			queries: []string{"a", "b", "c"},
			ranked:  []matcher.RankResult{mkResult()},
			want: []PolicyDecision{
				{Query: "a", Output: "a", Action: PolicyActionPassthrough, Reason: PolicyReasonNoCandidates},
				{Query: "b", Output: "b", Action: PolicyActionPassthrough, Reason: PolicyReasonShortSlice},
				{Query: "c", Output: "c", Action: PolicyActionPassthrough, Reason: PolicyReasonShortSlice},
			},
		},
		{
			name:    "nil ranked falls back to every query",
			queries: []string{"a", "b"},
			want: []PolicyDecision{
				{Query: "a", Output: "a", Action: PolicyActionPassthrough, Reason: PolicyReasonShortSlice},
				{Query: "b", Output: "b", Action: PolicyActionPassthrough, Reason: PolicyReasonShortSlice},
			},
		},
		{
			name:    "empty candidates passes the query through",
			queries: []string{"foo"},
			ranked:  []matcher.RankResult{mkResult()},
			want: []PolicyDecision{
				{Query: "foo", Output: "foo", Action: PolicyActionPassthrough, Reason: PolicyReasonNoCandidates},
			},
		},
		{
			name:    "identity marks the query as the exact match",
			queries: []string{"foo"},
			ranked: []matcher.RankResult{
				mkResult(cand("foo", 1.0), cand("bar", 0.5)),
			},
			want: []PolicyDecision{
				{Query: "foo", Output: "foo", Target: "foo", Sim: 1.0, Action: PolicyActionReplace, Reason: PolicyReasonIdentity},
			},
		},
		{
			name:    "candidate neighbour is a band subject",
			queries: []string{"foo"},
			ranked: []matcher.RankResult{
				mkResult(cand("foobar", 0.92), cand("bar", 0.5)),
			},
			want: []PolicyDecision{
				{Query: "foo", Output: "foo", Target: "foobar", Sim: 0.92, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
		{
			name:    "high similarity stays a band subject",
			queries: []string{"social revolution"},
			ranked:  []matcher.RankResult{mkResult(cand("revolution", 0.99))},
			want: []PolicyDecision{
				{Query: "social revolution", Output: "social revolution", Target: "revolution", Sim: 0.99, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
		{
			name:    "partial token overlap stays a band subject",
			queries: []string{"access control"},
			ranked:  []matcher.RankResult{mkResult(cand("remote control", 0.92))},
			want: []PolicyDecision{
				{Query: "access control", Output: "access control", Target: "remote control", Sim: 0.92, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
		{
			name:    "negation pair stays a band subject",
			queries: []string{"anti fascism"},
			ranked:  []matcher.RankResult{mkResult(cand("fascism", 0.95))},
			want: []PolicyDecision{
				{Query: "anti fascism", Output: "anti fascism", Target: "fascism", Sim: 0.95, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
		{
			name:    "subset direction stays a band subject",
			queries: []string{"democracy"},
			ranked:  []matcher.RankResult{mkResult(cand("direct democracy", 0.89))},
			want: []PolicyDecision{
				{Query: "democracy", Output: "democracy", Target: "direct democracy", Sim: 0.89, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
		{
			name:    "disjoint candidate stays a band subject",
			queries: []string{"foo"},
			ranked:  []matcher.RankResult{mkResult(cand("bar", 0.5))},
			want: []PolicyDecision{
				{Query: "foo", Output: "foo", Target: "bar", Sim: 0.5, Action: PolicyActionKeep, Reason: PolicyReasonBand},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EvaluatePolicy(tt.queries, tt.ranked)
			assertDecisions(t, got, tt.want)
		})
	}
}

func assertDecisions(t *testing.T, got, want []PolicyDecision) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("decision count = %d, want %d (got=%+v want=%+v)", len(got), len(want), got, want)
	}
	for i := range got {
		if got[i].Query != want[i].Query {
			t.Errorf("decision[%d].Query = %q, want %q", i, got[i].Query, want[i].Query)
		}
		if got[i].Output != want[i].Output {
			t.Errorf("decision[%d].Output = %q, want %q", i, got[i].Output, want[i].Output)
		}
		if got[i].Target != want[i].Target {
			t.Errorf("decision[%d].Target = %q, want %q", i, got[i].Target, want[i].Target)
		}
		if got[i].Sim != want[i].Sim {
			t.Errorf("decision[%d].Sim = %v, want %v", i, got[i].Sim, want[i].Sim)
		}
		if got[i].Action != want[i].Action {
			t.Errorf("decision[%d].Action = %v, want %v", i, got[i].Action, want[i].Action)
		}
		if got[i].Reason != want[i].Reason {
			t.Errorf("decision[%d].Reason = %q, want %q", i, got[i].Reason, want[i].Reason)
		}
	}
}
