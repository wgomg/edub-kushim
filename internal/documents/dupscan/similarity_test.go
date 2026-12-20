package dupscan

import (
	"slices"
	"testing"
)

func collectTokenHashes(text string) []uint64 {
	var out []uint64
	forEachTokenHash(text, func(tok uint64) {
		out = append(out, tok)
	})
	return out
}

func TestForEachTokenHash(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		count int
	}{
		{"empty text yields no tokens", "", 0},
		{"punctuation splits tokens", "Hello, World!", 2},
		{"digits join letters into one run", "a1b2", 1},
		{"unicode letters and digits tokenize", "Ñandú-Strasse 42", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(collectTokenHashes(tc.text)); got != tc.count {
				t.Errorf("token count = %d, want %d", got, tc.count)
			}
		})
	}
	if got := collectTokenHashes("Hello"); len(got) != 1 || got[0] != collectTokenHashes("hello")[0] {
		t.Error("token hashing must be case-insensitive")
	}
	if got := collectTokenHashes("STRAßE"); len(got) != 1 || got[0] != collectTokenHashes("straße")[0] {
		t.Error("uppercase unicode runes must fold to the same token")
	}
	if got := collectTokenHashes("Straße"); len(got) != 1 || got[0] == collectTokenHashes("Strasse")[0] {
		t.Error("ß and ss are different runes and must hash differently")
	}
}

func TestExactShingleSet(t *testing.T) {
	a := exactShingleSet("the quick brown fox jumps over the lazy dog")
	b := exactShingleSet("the quick brown fox jumps over the lazy dog")
	if !slices.Equal(a, b) {
		t.Error("identical texts must produce identical shingle sets")
	}
	if !slices.IsSorted(a) {
		t.Error("shingle sets must be sorted")
	}
	seen := map[uint64]bool{}
	for _, h := range a {
		if seen[h] {
			t.Error("shingle sets must be deduplicated")
		}
		seen[h] = true
	}
	if short := exactShingleSet("two words"); len(short) != 0 {
		t.Errorf("text under %d tokens has no shingles, got %d", shingleSize, len(short))
	}
}

func TestBandKeys(t *testing.T) {
	first := bandKeys("the quick brown fox jumps over the lazy dog", 1)
	second := bandKeys("the quick brown fox jumps over the lazy dog", 2)
	if first != second {
		t.Error("non-empty texts ignore the seed: equal shingles must share band keys")
	}
	if emptyA, emptyB := bandKeys("", 1), bandKeys("", 2); emptyA == emptyB {
		t.Error("empty documents must be separated by their seed")
	}
}

func TestJaccardSorted(t *testing.T) {
	cases := []struct {
		name                 string
		a, b                 []uint64
		jaccard, containment float64
	}{
		{"identical sets score one on both signals", []uint64{1, 2, 3}, []uint64{1, 2, 3}, 1, 1},
		{"disjoint sets score zero on both signals", []uint64{1, 2}, []uint64{3, 4}, 0, 0},
		{"containment divides by the smaller set", []uint64{1}, []uint64{1, 2, 3}, 1.0 / 3.0, 1},
		{"empty sets score zero", nil, []uint64{1}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jaccard, containment := jaccardSorted(tc.a, tc.b)
			if jaccard != tc.jaccard || containment != tc.containment {
				t.Errorf("jaccardSorted = %v %v, want %v %v", jaccard, containment, tc.jaccard, tc.containment)
			}
		})
	}
}

func TestSetJaccardEmpty(t *testing.T) {
	if got := setJaccard(nil, []uint64{1}); got != 0 {
		t.Errorf("setJaccard with an empty side = %v, want 0", got)
	}
}

func TestAuthorJaccard(t *testing.T) {
	if _, ok := authorJaccard(nil, []string{"a"}); ok {
		t.Error("missing author data must be unavailable, not zero similarity")
	}
	if score, ok := authorJaccard([]string{"a"}, []string{"b"}); !ok || score != 0 {
		t.Errorf("disjoint authors = %v %v, want 0 true", score, ok)
	}
	if score, ok := authorJaccard([]string{"a", "b"}, []string{"a", "b"}); !ok || score != 1 {
		t.Errorf("identical authors = %v %v, want 1 true", score, ok)
	}
}

func TestSortedIntersectionCount(t *testing.T) {
	if got := sortedIntersectionCount([]int{1, 2, 4}, []int{2, 4, 6}); got != 2 {
		t.Errorf("numeric intersection = %d, want 2", got)
	}
	if got := sortedIntersectionCount([]string{"a"}, []string{"b"}); got != 0 {
		t.Errorf("string intersection = %d, want 0", got)
	}
}

func TestTitleTokenSet(t *testing.T) {
	got := titleTokenSet("The Quick the QUICK fox")
	if len(got) != 3 {
		t.Fatalf("title tokens = %d, want 3 after case folding and dedup", len(got))
	}
	if !slices.IsSorted(got) {
		t.Error("title token sets must be sorted")
	}
}

func bandPostingsFor(indexes []int, hash uint64) []bandPosting {
	postings := make([]bandPosting, 0, len(indexes))
	for _, idx := range indexes {
		postings = append(postings, bandPosting{key: bandKey{band: 0, hash: hash}, idx: int32(idx)})
	}
	return postings
}

func TestCandidatePairs_EnumeratesSmallGroupsFully(t *testing.T) {
	indexes := []int{3, 7, 9, 11, 20, 41, 42, 50, 61, 77}
	candidates := candidatePairs(bandPostingsFor(indexes, 7))
	if len(candidates) != 45 {
		t.Fatalf("candidate count = %d, want the full 45 pairs of a 10-member group", len(candidates))
	}
	for i, pr := range candidates {
		if pr.a >= pr.b {
			t.Fatalf("candidate %d = %v, want the lower index first", i, pr)
		}
		if i > 0 {
			prev := candidates[i-1]
			if prev.a > pr.a || (prev.a == pr.a && prev.b >= pr.b) {
				t.Fatalf("candidates must be sorted, %v before %v", prev, pr)
			}
		}
	}
}

func TestCandidatePairs_BoundsOversizedGroups(t *testing.T) {
	const groupSize = 120
	postings := make([]bandPosting, 0, groupSize)
	for i := range groupSize {
		postings = append(postings, bandPosting{key: bandKey{band: 0, hash: 7}, idx: int32(i)})
	}
	candidates := candidatePairs(postings)
	if want := 2*groupSize - 3; len(candidates) != want {
		t.Fatalf("candidate count = %d, want %d (bounded star plus chain)", len(candidates), want)
	}
	parent := make([]int, groupSize)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for _, pr := range candidates {
		if ra, rb := find(pr.a), find(pr.b); ra != rb {
			parent[ra] = rb
		}
	}
	roots := map[int]bool{}
	for i := range groupSize {
		roots[find(i)] = true
	}
	if len(roots) != 1 {
		t.Errorf("oversized group split into %d components, want one", len(roots))
	}
}

func TestCandidatePairs_DeduplicatesAcrossSources(t *testing.T) {
	indexes := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	postings := bandPostingsFor(indexes, 7)
	groups := map[string][]int{"text-hash": indexes}
	candidates := candidatePairs(postings, groups)
	if len(candidates) != 45 {
		t.Fatalf("candidate count = %d, want 45 after deduplicating band and tier-0 proposals", len(candidates))
	}
}

func TestCandidatePairs_Deterministic(t *testing.T) {
	indexes := []int{5, 2, 8, 1}
	first := candidatePairs(bandPostingsFor(indexes, 3))
	second := candidatePairs(bandPostingsFor(indexes, 3))
	if !slices.Equal(first, second) {
		t.Error("candidate generation must be deterministic for the same input")
	}
}
